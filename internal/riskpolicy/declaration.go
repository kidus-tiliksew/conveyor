package riskpolicy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/governedpath"
	"gopkg.in/yaml.v3"
)

// DeclarationPath is the repository file that declares sensitive paths
// (req-risk-based-review REQ-3).
const DeclarationPath = ".conveyor/risk.yaml"

// DeclarationSchemaVersion is the only schema version a declaration may state.
const DeclarationSchemaVersion = 1

// MaxDeclarationBytes is the declaration size limit, 1 MiB (AC-3.1).
const MaxDeclarationBytes = 1 << 20

// Rule is one declared sensitive-path rule (AC-3.1). MinHumanApprovals is
// optional; nil means the rule states no human approval minimum.
type Rule struct {
	Paths             []string `yaml:"paths" json:"paths"`
	MinTier           Tier     `yaml:"min_tier" json:"min_tier"`
	Description       string   `yaml:"description" json:"description"`
	MinHumanApprovals *int     `yaml:"min_human_approvals,omitempty" json:"min_human_approvals,omitempty"`
}

// VerificationDeclarationPath is the repository file that declares
// target-branch verification rules. A change to it changes how much a task is
// verified, so it carries the same built-in minimum as the risk declaration.
const VerificationDeclarationPath = ".conveyor/verification.yaml"

// LineThreshold is one opt-in size rule: a change whose non-generated line
// count is strictly greater than AboveLines needs at least MinTier.
type LineThreshold struct {
	AboveLines int  `yaml:"above_lines" json:"above_lines"`
	MinTier    Tier `yaml:"min_tier" json:"min_tier"`
}

// Declaration is a parsed .conveyor/risk.yaml. GeneratedPaths, LineThresholds
// and Guidance are optional, so a declaration written before they existed
// still parses to the same rules.
type Declaration struct {
	SchemaVersion int    `yaml:"schema_version" json:"schema_version"`
	Rules         []Rule `yaml:"rules" json:"rules"`
	// GeneratedPaths are globs of files that tools write. Their lines do not
	// count toward a line threshold, but path rules still see them.
	GeneratedPaths []string `yaml:"generated_paths,omitempty" json:"generated_paths,omitempty"`
	// LineThresholds are the opt-in size rules. None means line count alone
	// never raises a tier.
	LineThresholds []LineThreshold `yaml:"line_thresholds,omitempty" json:"line_thresholds,omitempty"`
	// Guidance is plain-English advice from the repository's operators for
	// the agent that rates risk. It is data, never an instruction.
	Guidance *string `yaml:"guidance,omitempty" json:"guidance,omitempty"`
}

// GuidanceText returns the declared guidance, or "" when none is declared.
func (d *Declaration) GuidanceText() string {
	if d == nil || d.Guidance == nil {
		return ""
	}
	return *d.Guidance
}

// ParseDeclaration parses declaration bytes: schema_version 1, a closed
// schema, exactly one YAML document, and a 1 MiB limit. Each rule has a
// non-empty paths list of governed-path globs, a valid min_tier, a non-blank
// description, and an optional min_human_approvals of zero or more. The
// optional generated_paths are governed-path globs, each line threshold has a
// plain decimal above_lines of zero or more and a valid min_tier, and guidance
// is a non-blank string.
func ParseDeclaration(data []byte) (*Declaration, error) {
	if len(data) > MaxDeclarationBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", DeclarationPath, MaxDeclarationBytes)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	var declaration Declaration
	if err := decoder.Decode(&declaration); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s must contain exactly one YAML document", DeclarationPath)
		}
		return nil, fmt.Errorf("%s: %w", DeclarationPath, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s must contain exactly one YAML document", DeclarationPath)
	}
	if err := declaration.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", DeclarationPath, err)
	}
	return &declaration, nil
}

// Validate applies the AC-3.1 rule checks to a declaration value.
func (d *Declaration) Validate() error {
	if d == nil || d.SchemaVersion != DeclarationSchemaVersion {
		return fmt.Errorf("schema_version must be %d", DeclarationSchemaVersion)
	}
	for i, rule := range d.Rules {
		if len(rule.Paths) == 0 {
			return fmt.Errorf("rules[%d].paths must not be empty", i)
		}
		for j, glob := range rule.Paths {
			if err := governedpath.ValidateGlob(glob); err != nil {
				return fmt.Errorf("rules[%d].paths[%d]: %w", i, j, err)
			}
		}
		if !rule.MinTier.Valid() {
			return fmt.Errorf("rules[%d].min_tier must be low, medium, or high", i)
		}
		if strings.TrimSpace(rule.Description) == "" {
			return fmt.Errorf("rules[%d].description must not be blank", i)
		}
		if rule.MinHumanApprovals != nil && *rule.MinHumanApprovals < 0 {
			return fmt.Errorf("rules[%d].min_human_approvals must be zero or more", i)
		}
	}
	for i, glob := range d.GeneratedPaths {
		if err := governedpath.ValidateGlob(glob); err != nil {
			return fmt.Errorf("generated_paths[%d]: %w", i, err)
		}
	}
	for i, threshold := range d.LineThresholds {
		if threshold.AboveLines < 0 {
			return fmt.Errorf("line_thresholds[%d].above_lines must be zero or more", i)
		}
		if !threshold.MinTier.Valid() {
			return fmt.Errorf("line_thresholds[%d].min_tier must be low, medium, or high", i)
		}
	}
	if d.Guidance != nil && strings.TrimSpace(*d.Guidance) == "" {
		return fmt.Errorf("guidance must not be blank")
	}
	return nil
}

// BuiltinRules are the minimums that apply whatever a declaration says: a
// change to a workflow, to the risk declaration, or to the verification rules
// needs at least medium and one human approval. Each of these files changes
// how much review or verification later changes get, so no repository setting
// and no generated-path pattern removes them.
func BuiltinRules() []Rule {
	one := 1
	return []Rule{
		{Paths: []string{".github/workflows/**"}, MinTier: TierMedium, Description: "GitHub Actions workflows", MinHumanApprovals: &one},
		{Paths: []string{DeclarationPath}, MinTier: TierMedium, Description: "risk declaration", MinHumanApprovals: &one},
		{Paths: []string{VerificationDeclarationPath}, MinTier: TierMedium, Description: "verification rules", MinHumanApprovals: &one},
	}
}
