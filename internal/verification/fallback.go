package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
)

// Fallback states of a selection receipt (component-verification-kit-contract
// invariant 31).
const (
	FallbackSelected = "selected"
	FallbackStandby  = "standby"
	FallbackInvalid  = "invalid"
)

// FallbackSubjectID is the exercise ID of the frozen fallback contract.
const FallbackSubjectID = "fallback"

// Fallback is the optional schema-2 command a repository declares for a
// verification that selects no eligible kit (component-verification-kit-contract
// "Fallback field" table and invariant 28). It declares no permission, input,
// operation, assertion, evidence output, UI, stage, kind, or retry policy.
type Fallback struct {
	Description    string         `yaml:"description" json:"description"`
	Argv           []string       `yaml:"argv" json:"argv"`
	Cwd            string         `yaml:"cwd" json:"cwd"`
	TimeoutSeconds int            `yaml:"timeout_seconds" json:"timeout_seconds"`
	Prerequisites  []Prerequisite `yaml:"prerequisites,omitempty" json:"prerequisites,omitempty"`
	// Diagnostics hold every refusal at manifest.fallback or below it. They
	// never reach Manifest.Diagnostics, so no kit entry changes (invariant 29).
	Diagnostics []Diagnostic `yaml:"-" json:"-"`
}

// FallbackReceipt is the receipt's fallback field (component-verification-kit-contract
// "Receipt").
type FallbackReceipt struct {
	Digest  string            `json:"digest"`
	State   string            `json:"state"`
	Reasons []SelectionReason `json:"reasons"`
}

// FallbackDigest is the SHA-256 of the normalized declaration, encoded as
// compact JSON in the field order description, argv, cwd, timeout_seconds,
// prerequisites, with absent prerequisites as an empty array. It reads no
// tree, so forge and checkout callers produce the same digest
// (component-verification-kit-contract invariant 30).
func FallbackDigest(f Fallback) string {
	argv := f.Argv
	if argv == nil {
		argv = []string{}
	}
	prerequisites := f.Prerequisites
	if prerequisites == nil {
		prerequisites = []Prerequisite{}
	}
	// Strings, string slices and ints always encode.
	data, _ := json.Marshal(struct {
		Description    string         `json:"description"`
		Argv           []string       `json:"argv"`
		Cwd            string         `json:"cwd"`
		TimeoutSeconds int            `json:"timeout_seconds"`
		Prerequisites  []Prerequisite `json:"prerequisites"`
	}{f.Description, argv, f.Cwd, f.TimeoutSeconds, prerequisites})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Exercise is the frozen contract that start admission, preflight, the runner
// and the success evaluator read for the fallback subject: a script with the
// declared command, no slot, and operator_action_required retry. Under
// --parallel N it runs as an isolated subject
// (component-verification-runner invariant 45).
func (f Fallback) Exercise() Exercise {
	prerequisites := append([]Prerequisite{}, f.Prerequisites...)
	return Exercise{
		ID:                 FallbackSubjectID,
		Description:        f.Description,
		Stages:             []string{"verify"},
		Kind:               "script",
		Argv:               append([]string{}, f.Argv...),
		Cwd:                f.Cwd,
		TimeoutSeconds:     f.TimeoutSeconds,
		Prerequisites:      prerequisites,
		Permissions:        []Permission{},
		Inputs:             []Input{},
		RequiredAssertions: []Assertion{},
		RetryPolicy:        "operator_action_required",
		RunIsolated:        true,
		Operations:         []Operation{},
		EvidenceOutputs:    []EvidenceOutput{},
		Supports:           []Support{},
	}
}

// validateFallback applies the kit rules to the fallback with the repository
// root as the kit root (component-verification-kit-contract invariant 28).
func validateFallback(f Fallback, check PathCheck) []Diagnostic {
	const p = "manifest.fallback"
	var ds []Diagnostic
	add := func(field, msg string) { ds = append(ds, Diagnostic{p + "." + field, msg}) }
	if msg := descriptionRule(f.Description, MaxDescription); msg != "" {
		add("description", msg)
	}
	if err := entrypointRule(f.Argv, ".", f.Cwd, check); err != nil {
		add("argv", err.Error())
	}
	if err := safePath(f.Cwd); err != nil {
		add("cwd", err.Error())
	} else if err := pathRule(check, ".", path.Join(".", f.Cwd)); err != nil {
		add("cwd", err.Error())
	}
	if f.TimeoutSeconds <= 0 {
		add("timeout_seconds", "positive timeout required")
	}
	seen := map[string]bool{}
	for j, v := range f.Prerequisites {
		field := fmt.Sprintf("prerequisites[%d]", j)
		if v.ID == "" || seen[v.ID] {
			add(field+".id", "missing or duplicate prerequisite ID")
		}
		seen[v.ID] = true
		if v.Kind != "executable" {
			add(field+".kind", "fallback prerequisites must be executable")
		}
		if v.EnvironmentBinding == "" {
			add(field+".environment_binding", "required binding")
		}
	}
	return ds
}

// CheckFallbackTree proves what PathCheck cannot: the working directory is a
// committed directory and an entrypoint holding a slash is a committed regular
// file, not a symlink, gitlink or directory (component-verification-kit-contract
// invariant 28). lookup returns the Git mode of a repository-relative path in
// the exact tree the caller reads. Each refusal joins f.Diagnostics and the
// returned error. A fallback that already holds a diagnostic is left alone.
func CheckFallbackTree(f *Fallback, lookup func(path string) (mode string, ok bool)) error {
	if f == nil || len(f.Diagnostics) > 0 {
		return nil
	}
	var errs []error
	add := func(field, msg string) {
		d := Diagnostic{"manifest.fallback." + field, msg}
		f.Diagnostics = append(f.Diagnostics, d)
		errs = append(errs, d)
	}
	cwd := path.Clean(f.Cwd)
	if cwd != "." {
		if mode, ok := lookup(cwd); !ok || mode != "040000" {
			add("cwd", "working directory must be a committed directory")
		}
	}
	if len(f.Argv) > 0 && strings.Contains(f.Argv[0], "/") {
		if mode, ok := lookup(path.Join(cwd, f.Argv[0])); !ok || (mode != "100644" && mode != "100755") {
			add("argv", "entrypoint must be a committed regular file")
		}
	}
	return errors.Join(errs...)
}

// evaluateFallback sets the receipt's fallback field (component-verification-kit-contract
// invariant 31). It reads only the manifest and the kit receipts already set.
func evaluateFallback(m *Manifest, r SelectionReceipt) *FallbackReceipt {
	if m.Fallback == nil {
		return nil
	}
	out := &FallbackReceipt{State: FallbackInvalid, Reasons: []SelectionReason{}}
	ds := m.Fallback.Diagnostics
	if len(ds) == 0 {
		ds = validateFallback(*m.Fallback, nil)
	}
	switch {
	case len(ds) > 0:
		for _, d := range ds {
			out.Reasons = append(out.Reasons, SelectionReason{Code: "invalid_entry", Path: d.Path, Message: d.Message})
		}
	case len(r.Diagnostics) > 0:
		out.Reasons = append(out.Reasons, SelectionReason{Code: "invalid_manifest_or_context"})
	default:
		out.Digest = FallbackDigest(*m.Fallback)
		out.State = FallbackSelected
		for _, k := range r.Kits {
			if k.Eligibility == "eligible" {
				out.State = FallbackStandby
			}
		}
	}
	return out
}
