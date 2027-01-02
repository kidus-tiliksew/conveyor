package riskpolicy

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func lines(n int) *int { return &n }

func present(content string) DeclarationInput {
	return DeclarationInput{State: DeclarationPresent, Bytes: []byte(content)}
}

func TestParseDeclarationSizeFields(t *testing.T) {
	legacy := "schema_version: 1\nrules:\n  - paths: [internal/**]\n    min_tier: high\n    description: internal\n"
	declaration, err := ParseDeclaration([]byte(legacy))
	if err != nil || len(declaration.Rules) != 1 || declaration.GeneratedPaths != nil || declaration.LineThresholds != nil || declaration.Guidance != nil {
		t.Fatalf("legacy declaration=%+v, %v", declaration, err)
	}
	full := legacy + "generated_paths: [web/dist/**, \"**/*.pb.go\"]\nline_thresholds:\n  - {above_lines: 400, min_tier: medium}\n  - {above_lines: 0, min_tier: low}\nguidance: |\n  Treat billing code with care.\n"
	declaration, err = ParseDeclaration([]byte(full))
	if err != nil {
		t.Fatalf("full declaration: %v", err)
	}
	if len(declaration.GeneratedPaths) != 2 || len(declaration.LineThresholds) != 2 || declaration.LineThresholds[0] != (LineThreshold{AboveLines: 400, MinTier: TierMedium}) || declaration.GuidanceText() != "Treat billing code with care.\n" {
		t.Fatalf("full declaration=%+v", declaration)
	}
	if _, err := json.Marshal(declaration); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, content, want string }{
		{"unknown threshold key", "line_thresholds:\n  - {above_lines: 1, min_tier: low, below: 2}\n", "below"},
		{"missing above_lines", "line_thresholds:\n  - {min_tier: low}\n", "above_lines is required"},
		{"negative above_lines", "line_thresholds:\n  - {above_lines: -1, min_tier: low}\n", "zero or more"},
		{"overflowing above_lines", "line_thresholds:\n  - {above_lines: 99999999999999999999999, min_tier: low}\n", "cannot unmarshal"},
		{"fractional above_lines", "line_thresholds:\n  - {above_lines: 1.5, min_tier: low}\n", "cannot unmarshal"},
		{"hex above_lines", "line_thresholds:\n  - {above_lines: 0x10, min_tier: low}\n", "DecimalInt"},
		{"quoted above_lines", "line_thresholds:\n  - {above_lines: \"10\", min_tier: low}\n", "cannot unmarshal"},
		{"missing min_tier", "line_thresholds:\n  - {above_lines: 1}\n", "min_tier"},
		{"unknown min_tier", "line_thresholds:\n  - {above_lines: 1, min_tier: urgent}\n", "min_tier"},
		{"threshold not a mapping", "line_thresholds: [10]\n", "cannot unmarshal"},
		{"thresholds not a list", "line_thresholds: {above_lines: 1}\n", "cannot unmarshal"},
		{"invalid generated glob", "generated_paths: [\"/abs/**\"]\n", "generated_paths[0]"},
		{"generated paths not a list", "generated_paths: web/dist/**\n", "cannot unmarshal"},
		{"blank guidance", "guidance: \"  \"\n", "guidance must not be blank"},
		{"numeric guidance", "guidance: 12\n", "guidance"},
		{"list guidance", "guidance: [a]\n", "guidance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDeclaration([]byte("schema_version: 1\nrules: []\n" + tc.content))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestCountNonGeneratedLines(t *testing.T) {
	generated, err := CompileGlobs([]string{"gen/**", "**/*.pb.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		files []FileLines
		want  int
		err   string
	}{
		{"empty change", nil, 0, ""},
		{"ordinary edit", []FileLines{{Path: "a.go", Additions: lines(3), Deletions: lines(2)}}, 5, ""},
		{"generated only", []FileLines{{Path: "gen/x.go", Additions: lines(900), Deletions: lines(10)}, {Path: "api/v1.pb.go", Additions: lines(5), Deletions: lines(0)}}, 0, ""},
		{"mixed", []FileLines{{Path: "gen/x.go", Additions: lines(900), Deletions: lines(0)}, {Path: "main.go", Additions: lines(7), Deletions: lines(1)}}, 8, ""},
		{"deletion", []FileLines{{Path: "old.go", Additions: lines(0), Deletions: lines(40)}}, 40, ""},
		{"rename out of generated", []FileLines{{Path: "src/x.go", PreviousPath: "gen/x.go", Additions: lines(4), Deletions: lines(6)}}, 4, ""},
		{"rename into generated", []FileLines{{Path: "gen/x.go", PreviousPath: "src/x.go", Additions: lines(4), Deletions: lines(6)}}, 6, ""},
		{"quoted name", []FileLines{{Path: "docs/caf\u00e9 menu.md", Additions: lines(2), Deletions: lines(0)}}, 2, ""},
		{"binary adds nothing", []FileLines{{Path: "logo.png", Binary: true}, {Path: "a.go", Additions: lines(1), Deletions: lines(0)}}, 1, ""},
		{"missing count", []FileLines{{Path: "a.go", Additions: lines(1)}}, 0, "no line count"},
		{"negative count", []FileLines{{Path: "a.go", Additions: lines(-1), Deletions: lines(0)}}, 0, "negative"},
		{"overflow", []FileLines{{Path: "a.go", Additions: lines(maxInt), Deletions: lines(1)}}, 0, "too large"},
		{"no path", []FileLines{{Additions: lines(1), Deletions: lines(0)}}, 0, "no path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CountNonGeneratedLines(tc.files, generated)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("count=%d err=%v, want error %q", got, err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("count=%d err=%v, want %d", got, err, tc.want)
			}
		})
	}
}

func TestSizeFloor(t *testing.T) {
	thresholds := []LineThreshold{{AboveLines: 100, MinTier: TierMedium}, {AboveLines: 500, MinTier: TierHigh}, {AboveLines: 50, MinTier: TierMedium}}
	for _, tc := range []struct {
		lines     int
		tier      Tier
		threshold *LineThreshold
	}{
		{0, "", nil},
		{50, "", nil},
		{51, TierMedium, &thresholds[2]},
		{100, TierMedium, &thresholds[2]},
		{101, TierMedium, &thresholds[0]},
		{500, TierMedium, &thresholds[0]},
		{501, TierHigh, &thresholds[1]},
	} {
		tier, threshold := SizeFloor(thresholds, tc.lines)
		if tier != tc.tier || (threshold == nil) != (tc.threshold == nil) || (threshold != nil && *threshold != *tc.threshold) {
			t.Fatalf("SizeFloor(%d)=%s %+v, want %s %+v", tc.lines, tier, threshold, tc.tier, tc.threshold)
		}
	}
	if tier, threshold := SizeFloor(nil, 1<<30); tier != "" || threshold != nil {
		t.Fatalf("no thresholds gave %s %+v", tier, threshold)
	}
	if tier, threshold := SizeFloor([]LineThreshold{}, 1<<30); tier != "" || threshold != nil {
		t.Fatalf("an empty threshold list gave %s %+v", tier, threshold)
	}
}

func TestPathMinimumsLineThresholds(t *testing.T) {
	const base = "schema_version: 1\nrules: []\ngenerated_paths: [gen/**]\n"
	const thresholds = "line_thresholds:\n  - {above_lines: 10, min_tier: medium}\n  - {above_lines: 100, min_tier: high}\n"
	complete := func(files ...FileLines) *FileInput { return &FileInput{Files: files, Complete: true} }
	for _, tc := range []struct {
		name    string
		decl    DeclarationInput
		files   *FileInput
		tier    Tier
		lines   *int
		reason  string
		decided *LineThreshold
	}{
		{"absent declaration sets no size floor", DeclarationInput{State: DeclarationAbsent}, complete(FileLines{Path: "a.go", Additions: lines(5000), Deletions: lines(0)}), TierLow, lines(5000), "", nil},
		{"no thresholds sets no size floor", present(base), complete(FileLines{Path: "a.go", Additions: lines(5000), Deletions: lines(0)}), TierLow, lines(5000), "", nil},
		{"empty threshold list sets no size floor", present(base + "line_thresholds: []\n"), complete(FileLines{Path: "a.go", Additions: lines(5000), Deletions: lines(0)}), TierLow, lines(5000), "", nil},
		{"equality does not exceed", present(base + thresholds), complete(FileLines{Path: "a.go", Additions: lines(10), Deletions: lines(0)}), TierLow, lines(10), "", nil},
		{"one line over", present(base + thresholds), complete(FileLines{Path: "a.go", Additions: lines(11), Deletions: lines(0)}), TierMedium, lines(11), "", &LineThreshold{AboveLines: 10, MinTier: TierMedium}},
		{"largest exceeded wins", present(base + thresholds), complete(FileLines{Path: "a.go", Additions: lines(60), Deletions: lines(41)}), TierHigh, lines(101), "", &LineThreshold{AboveLines: 100, MinTier: TierHigh}},
		{"generated lines do not count", present(base + thresholds), complete(FileLines{Path: "gen/a.go", Additions: lines(900), Deletions: lines(0)}, FileLines{Path: "b.go", Additions: lines(3), Deletions: lines(0)}), TierLow, lines(3), "", nil},
		{"incomplete files with thresholds take high", present(base + thresholds), &FileInput{Reason: "too many files"}, TierHigh, nil, "changed file names could not be read in full: too many files", nil},
		{"incomplete files without thresholds take high", present(base), &FileInput{Reason: "too many files"}, TierHigh, nil, "changed file names could not be read in full: too many files", nil},
		{"no file reader with thresholds takes high", present(base + thresholds), nil, TierHigh, nil, "no changed-file reader", nil},
		{"missing count with thresholds takes high", present(base + thresholds), complete(FileLines{Path: "a.go", Additions: lines(1)}), TierHigh, nil, "no line count", nil},
		{"missing count without thresholds is no floor", present(base), complete(FileLines{Path: "a.go", Additions: lines(1)}), TierLow, nil, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PathMinimums(PathInput{Declaration: tc.decl, ChangedPaths: []string{"a.go"}, ChangedPathsComplete: true, Files: tc.files})
			if got.Tier != tc.tier {
				t.Fatalf("tier=%s, want %s (%+v)", got.Tier, tc.tier, got)
			}
			if (got.NonGeneratedLines == nil) != (tc.lines == nil) || (got.NonGeneratedLines != nil && *got.NonGeneratedLines != *tc.lines) {
				t.Fatalf("lines=%v, want %v", got.NonGeneratedLines, tc.lines)
			}
			if tc.reason == "" && len(got.Reasons) != 0 || tc.reason != "" && (len(got.Reasons) != 1 || !strings.Contains(got.Reasons[0], tc.reason)) {
				t.Fatalf("reasons=%q, want %q", got.Reasons, tc.reason)
			}
			if (got.SizeThreshold == nil) != (tc.decided == nil) || (got.SizeThreshold != nil && *got.SizeThreshold != *tc.decided) {
				t.Fatalf("threshold=%+v, want %+v", got.SizeThreshold, tc.decided)
			}
			if len(got.Matches) != 0 {
				t.Fatalf("a size floor invented a path match: %+v", got.Matches)
			}
		})
	}
}

// A protected file renamed away keeps its minimum when another file of the
// same change has no line count and no threshold is declared.
func TestProtectedRenameIgnoresMissingCounts(t *testing.T) {
	files := &FileInput{Complete: true, Files: []FileLines{
		{Path: "docs/rules.yaml", PreviousPath: VerificationDeclarationPath, Additions: lines(0), Deletions: lines(0)},
		{Path: "big.bin", Additions: nil, Deletions: nil},
	}}
	for _, decl := range []DeclarationInput{{State: DeclarationAbsent}, present("schema_version: 1\nrules: []\n"), present("schema_version: 1\nrules: []\nline_thresholds:\n  - {above_lines: 1, min_tier: low}\n")} {
		got := PathMinimums(PathInput{Declaration: decl, ChangedPaths: []string{"docs/rules.yaml", "big.bin"}, ChangedPathsComplete: true, Files: files})
		if got.Tier.Rank() < TierMedium.Rank() || got.HumanApprovals != 1 || len(got.Matches) != 1 || got.Matches[0].Paths[0] != VerificationDeclarationPath {
			t.Fatalf("declaration %s: %+v, want the verification rules minimum", decl.State, got)
		}
	}
}

// A workflow, the risk declaration, and the verification rules keep their
// built-in minimum for every kind of change, even when a declaration lists
// them as generated.
func TestBuiltinRulesProtectPolicyFiles(t *testing.T) {
	everything := present("schema_version: 1\nrules: []\ngenerated_paths: [\"**\"]\nline_thresholds:\n  - {above_lines: 1000, min_tier: low}\n")
	for _, path := range []string{".github/workflows/ci.yml", DeclarationPath, VerificationDeclarationPath} {
		for _, tc := range []struct {
			name  string
			paths []string
			files []FileLines
		}{
			{"added", []string{path}, []FileLines{{Path: path, Additions: lines(3), Deletions: lines(0)}}},
			{"modified", []string{path}, []FileLines{{Path: path, Additions: lines(1), Deletions: lines(1)}}},
			{"removed", []string{path}, []FileLines{{Path: path, Additions: lines(0), Deletions: lines(3)}}},
			{"renamed away", []string{"moved.yaml"}, []FileLines{{Path: "moved.yaml", PreviousPath: path, Additions: lines(0), Deletions: lines(0)}}},
		} {
			got := PathMinimums(PathInput{Declaration: everything, ChangedPaths: tc.paths, ChangedPathsComplete: true, Files: &FileInput{Files: tc.files, Complete: true}})
			if got.Tier != TierMedium || got.HumanApprovals != 1 || len(got.Matches) != 1 || got.Matches[0].Source != RuleBuiltin {
				t.Fatalf("%s %s: %+v, want medium with one approval from a built-in rule", path, tc.name, got)
			}
		}
	}
}

func TestVerificationScopeOrder(t *testing.T) {
	scopes := []VerificationScope{"", ScopeNarrow, ScopeStandard, ScopeFull}
	for i, a := range scopes {
		for j, b := range scopes {
			want := scopes[max(i, j)]
			if got := MaxVerificationScope(a, b); got != want {
				t.Fatalf("MaxVerificationScope(%q, %q)=%q, want %q", a, b, got, want)
			}
		}
	}
	if got := MaxVerificationScope("wide", ScopeNarrow); got != ScopeNarrow {
		t.Fatalf("an unknown scope won: %q", got)
	}
	if MaxVerificationScope() != "" {
		t.Fatal("no scope should give the empty scope")
	}
}

func TestTierVerificationScope(t *testing.T) {
	row := func(scope VerificationScope) Requirement {
		return Requirement{AgentReviews: 1, HumanApprovals: 0, VerificationScope: scope}
	}
	for _, tc := range []struct {
		name  string
		table Table
		err   string
	}{
		{"legacy table without scopes", Table{Low: row(""), Medium: row(""), High: row("")}, ""},
		{"widening scopes", Table{Low: row(ScopeNarrow), Medium: row(ScopeStandard), High: row(ScopeFull)}, ""},
		{"unset higher row", Table{Low: row(ScopeStandard), Medium: row(""), High: row(ScopeFull)}, ""},
		{"narrower higher row", Table{Low: row(ScopeFull), Medium: row(ScopeStandard), High: row(ScopeFull)}, "medium.verification_scope must not be narrower"},
		{"narrower after unset row", Table{Low: row(ScopeFull), Medium: row(""), High: row(ScopeNarrow)}, "high.verification_scope must not be narrower"},
		{"unknown scope", Table{Low: row("wide"), Medium: row(""), High: row("")}, "must be narrow, standard, or full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.table.Validate()
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("Validate=%v, want %q", err, tc.err)
			}
		})
	}
	// A tier rise only widens the scope, even past an unset row.
	table := Table{Low: row(ScopeStandard), Medium: row(""), High: row(ScopeFull)}
	if table.ScopeFor(TierLow) != ScopeStandard || table.ScopeFor(TierMedium) != ScopeStandard || table.ScopeFor(TierHigh) != ScopeFull || table.ScopeFor("") != ScopeFull {
		t.Fatalf("ScopeFor gave %q %q %q", table.ScopeFor(TierLow), table.ScopeFor(TierMedium), table.ScopeFor(TierHigh))
	}
	enforce := &Policy{Mode: ModeEnforce, Tiers: table}
	record := &Policy{Mode: ModeRecord, Tiers: table}
	previous := -1
	for _, tier := range Tiers {
		got := CalculateRequirements(RequirementInput{Policy: enforce, Tier: tier, Floors: Floors{SeatMinimum: 1}})
		if got.Effective.VerificationScope != table.ScopeFor(tier) || got.Effective.VerificationScope.Rank() < previous {
			t.Fatalf("enforce %s: %+v", tier, got)
		}
		previous = got.Effective.VerificationScope.Rank()
		recorded := CalculateRequirements(RequirementInput{Policy: record, Tier: tier, Floors: Floors{SeatMinimum: 1}})
		if recorded.Effective.VerificationScope != "" || recorded.Calculated.VerificationScope != table.ScopeFor(tier) {
			t.Fatalf("record %s changed what is in effect: %+v", tier, recorded)
		}
	}
	if got := CalculateRequirements(RequirementInput{Policy: &Policy{Mode: ModeOff, Tiers: table}, Tier: TierHigh}); got.Calculated.VerificationScope != "" || got.Effective.VerificationScope != "" {
		t.Fatalf("off calculated a scope: %+v", got)
	}
}

func TestSettingsVerificationScopeRoundTrip(t *testing.T) {
	content := "mode: enforce\ntiers:\n  low: {agent_reviews: 1, human_approvals: 0, verification_scope: narrow}\n  medium: {agent_reviews: 1, human_approvals: 1}\n  high: {agent_reviews: 2, human_approvals: 2, verification_scope: full}\n"
	decoder := yaml.NewDecoder(strings.NewReader(content))
	decoder.KnownFields(true)
	var settings Settings
	if err := decoder.Decode(&settings); err != nil {
		t.Fatal(err)
	}
	policy, err := settings.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if policy.Tiers.Low.VerificationScope != ScopeNarrow || policy.Tiers.Medium.VerificationScope != "" || policy.Tiers.High.VerificationScope != ScopeFull {
		t.Fatalf("resolved tiers %+v", policy.Tiers)
	}
	saved := SettingsFor(policy)
	if saved.Tiers.Medium.VerificationScope != nil || *saved.Tiers.High.VerificationScope != ScopeFull {
		t.Fatalf("saved settings %+v", saved.Tiers)
	}
	clone := saved.Clone()
	*clone.Tiers.High.VerificationScope = ScopeNarrow
	if *saved.Tiers.High.VerificationScope != ScopeFull {
		t.Fatal("a clone shares the scope with its source")
	}
	again, err := saved.Resolve()
	if err != nil || again != policy {
		t.Fatalf("round trip=%+v, %v; want %+v", again, err, policy)
	}
	// A frozen policy written before scopes existed reads with no scope.
	var frozen Policy
	if err := json.Unmarshal([]byte(`{"mode":"enforce","tiers":{"low":{"agent_reviews":1,"human_approvals":0},"medium":{"agent_reviews":1,"human_approvals":1},"high":{"agent_reviews":2,"human_approvals":2}}}`), &frozen); err != nil || frozen.Tiers.ScopeFor(TierHigh) != "" {
		t.Fatalf("legacy frozen policy=%+v, %v", frozen, err)
	}
	encoded, _ := json.Marshal(frozen)
	if strings.Contains(string(encoded), "verification_scope") {
		t.Fatalf("a legacy policy gained a scope when written again: %s", encoded)
	}
	bad := "mode: enforce\ntiers:\n  low: {agent_reviews: 1, human_approvals: 0, verification_scope: wide}\n  medium: {agent_reviews: 1, human_approvals: 1}\n  high: {agent_reviews: 2, human_approvals: 2}\n"
	var badSettings Settings
	if err := yaml.Unmarshal([]byte(bad), &badSettings); err != nil {
		t.Fatal(err)
	}
	if _, err := badSettings.Resolve(); err == nil || !strings.Contains(err.Error(), "low.verification_scope") {
		t.Fatalf("unknown scope err=%v", err)
	}
}

// A change to the verification rules needs one person only under enforce.
// Record calculates that need without putting it in effect, and off adds
// nothing. The calculation reads no decision mode, so every mode gets the
// same answer.
func TestVerificationRulesChangeApprovalByMode(t *testing.T) {
	minimum := PathMinimums(PathInput{Declaration: DeclarationInput{State: DeclarationAbsent}, ChangedPaths: []string{VerificationDeclarationPath}, ChangedPathsComplete: true})
	table := Table{Low: Requirement{AgentReviews: 1}, Medium: Requirement{AgentReviews: 1}, High: Requirement{AgentReviews: 1}}
	for _, tc := range []struct {
		mode               Mode
		effective, derived int
	}{{ModeEnforce, 1, 1}, {ModeRecord, 0, 1}, {ModeOff, 0, 0}} {
		got := CalculateRequirements(RequirementInput{Policy: &Policy{Mode: tc.mode, Tiers: table}, Tier: minimum.Tier, PathHumanApprovals: minimum.HumanApprovals, Floors: Floors{SeatMinimum: 1}})
		if got.Effective.HumanApprovals != tc.effective || got.Calculated.HumanApprovals != tc.derived {
			t.Fatalf("%s: %+v, want %d in effect and %d calculated", tc.mode, got, tc.effective, tc.derived)
		}
	}
	// An existing merge gate still needs its approval under every mode.
	if got := CalculateRequirements(RequirementInput{Policy: &Policy{Mode: ModeRecord, Tiers: table}, Tier: minimum.Tier, Floors: Floors{SeatMinimum: 1, MergeGate: true}}); got.Effective.HumanApprovals != 1 {
		t.Fatalf("record dropped the merge gate approval: %+v", got)
	}
}
