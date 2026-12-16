package verification

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const validFallbackYAML = `fallback:
  description: Runs the repository's unit tests for the changed packages.
  argv: [./scripts/fallback.sh, --changed]
  cwd: .
  timeout_seconds: 600
  prerequisites:
    - id: go
      kind: executable
      environment_binding: GO
`

func withFallback(manifest, fallback string) string {
	return strings.TrimRight(manifest, "\n") + "\n" + fallback
}

func eligibleContext(m *Manifest) SelectionContext {
	return SelectionContext{Pins: kitPins(m.Kits[0]), Stage: "verify", ManifestRevision: "sha"}
}

// TestFallbackSelectionStates covers the receipt state of a declared fallback
// (component-verification-kit-contract invariant 31).
func TestFallbackSelectionStates(t *testing.T) {
	m := parseV2(t, withFallback(validManifestV2, validFallbackYAML))
	trees := map[string][]TreeEntry{"sample": fixtureTree()}

	r := Evaluate(m, SelectionContext{Stage: "verify"}, trees)
	if r.Fallback == nil || r.Fallback.State != FallbackSelected || r.Fallback.Digest != FallbackDigest(*m.Fallback) || r.Invalid() {
		t.Fatalf("no eligible kit: fallback = %+v invalid=%v", r.Fallback, r.Invalid())
	}
	r = Evaluate(m, eligibleContext(m), trees)
	if r.Kits[0].Eligibility != "eligible" || r.Fallback.State != FallbackStandby {
		t.Fatalf("eligible kit: kit=%s fallback=%+v", r.Kits[0].Eligibility, r.Fallback)
	}

	invalid, err := Parse(strings.NewReader(withFallback(validManifestV2, strings.Replace(validFallbackYAML, "timeout_seconds: 600", "timeout_seconds: 0", 1))), nil)
	if err == nil {
		t.Fatal("invalid fallback parsed without error")
	}
	r = Evaluate(invalid, eligibleContext(invalid), trees)
	if r.Fallback.State != FallbackInvalid || !r.Invalid() || r.Kits[0].Eligibility != "eligible" {
		t.Fatalf("fallback diagnostic: fallback=%+v kit=%s", r.Fallback, r.Kits[0].Eligibility)
	}
	if len(r.Fallback.Reasons) != 1 || r.Fallback.Reasons[0].Code != "invalid_entry" || r.Fallback.Reasons[0].Path != "manifest.fallback.timeout_seconds" {
		t.Fatalf("reasons = %+v", r.Fallback.Reasons)
	}

	r = Evaluate(m, SelectionContext{Stage: "verify"}, nil)
	r2 := Evaluate(&Manifest{SchemaVersion: 2, Fallback: m.Fallback, Diagnostics: []Diagnostic{{"manifest", "broken"}}}, SelectionContext{Stage: "verify"}, nil)
	if r2.Fallback.State != FallbackInvalid || r2.Fallback.Reasons[0].Code != "invalid_manifest_or_context" {
		t.Fatalf("manifest diagnostic: %+v (control %+v)", r2.Fallback, r.Fallback)
	}

	none := Evaluate(parseV2(t, validManifestV2), eligibleContext(m), trees)
	if none.Fallback != nil {
		t.Fatalf("receipt without a declaration has fallback %+v", none.Fallback)
	}
}

// TestFallbackRefusals gives one refusal per rule of invariant 28. Under
// schema 2 each leaves every kit receipt identical to the manifest without
// the fallback.
func TestFallbackRefusals(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "fallback.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	filesystem, err := FilesystemPathCheck(root)
	if err != nil {
		t.Fatal(err)
	}
	// Only the fallback's paths are checked on disk; the fixture kit's tree
	// under kits/ is not materialized.
	check := func(boundary, relative string) error {
		if boundary != "." || strings.HasPrefix(relative, "kits") {
			return nil
		}
		return filesystem(boundary, relative)
	}
	replace := func(old, new string) string { return strings.Replace(validFallbackYAML, old, new, 1) }
	cases := map[string]string{
		"unknown permissions":       validFallbackYAML + "  permissions: []\n",
		"unknown stages":            validFallbackYAML + "  stages: [verify]\n",
		"unknown kind":              validFallbackYAML + "  kind: script\n",
		"unknown retry_policy":      validFallbackYAML + "  retry_policy: operator_action_required\n",
		"missing description":       replace("  description: Runs the repository's unit tests for the changed packages.\n", ""),
		"blank argv":                replace("[./scripts/fallback.sh, --changed]", `[" "]`),
		"missing cwd":               replace("  cwd: .\n", ""),
		"nonexistent cwd":           replace("cwd: .", "cwd: missing"),
		"entrypoint outside repo":   replace("./scripts/fallback.sh", "../outside.sh"),
		"zero timeout":              replace("timeout_seconds: 600", "timeout_seconds: 0"),
		"service prerequisite":      replace("kind: executable", "kind: service"),
		"duplicate prerequisite":    validFallbackYAML + "    - id: go\n      kind: executable\n      environment_binding: GO2\n",
		"missing binding":           replace("      environment_binding: GO\n", ""),
		"anchor":                    strings.Replace(validFallbackYAML, "fallback:", "fallback: &f", 1),
		"repeated key":              validFallbackYAML + validFallbackYAML,
		"alias":                     strings.Replace(replace("description: Runs", "description: &d Runs"), "cwd: .", "cwd: *d", 1),
		"entrypoint does not exist": replace("./scripts/fallback.sh", "./scripts/missing.sh"),
	}
	base, err := Parse(strings.NewReader(validManifestV2), check)
	if err != nil {
		t.Fatal(err)
	}
	trees := map[string][]TreeEntry{"sample": fixtureTree()}
	want := Evaluate(base, eligibleContext(base), trees).Kits
	for name, fallback := range cases {
		t.Run(name, func(t *testing.T) {
			m, err := Parse(strings.NewReader(withFallback(validManifestV2, fallback)), check)
			if err == nil {
				t.Fatal("Parse accepted the fallback")
			}
			if m == nil || m.Fallback == nil || len(m.Fallback.Diagnostics) == 0 {
				t.Fatalf("no fallback diagnostic: %v", err)
			}
			r := Evaluate(m, eligibleContext(m), trees)
			if r.Fallback.State != FallbackInvalid {
				t.Fatalf("state = %s", r.Fallback.State)
			}
			if !reflect.DeepEqual(r.Kits, want) {
				t.Fatalf("kit receipts changed:\n got %+v\nwant %+v", r.Kits, want)
			}
		})
	}
	if _, err := Parse(strings.NewReader(withFallback(validManifest, validFallbackYAML)), nil); err == nil || !strings.Contains(err.Error(), "fallback requires schema_version 2") {
		t.Fatalf("schema 1 fallback: %v", err)
	}
}

// TestFallbackDigestGolden pins the digest of one fixed declaration
// (component-verification-kit-contract invariant 30): the forge path and
// kit validate both parse the same bytes, so both produce this value.
func TestFallbackDigestGolden(t *testing.T) {
	m := parseV2(t, withFallback(validManifestV2, validFallbackYAML))
	const golden = "e76b0d30c83b5d0ab504a7d039da3677f46c9b04328bc4e9075e2981bc9023a5"
	got := FallbackDigest(*m.Fallback)
	if got != golden {
		t.Fatalf("digest = %s, want %s", got, golden)
	}
	if len(got) != 64 {
		t.Fatalf("digest = %q", got)
	}
	plain := *m.Fallback
	plain.Prerequisites = nil
	if FallbackDigest(plain) == got || FallbackDigest(Fallback{Description: plain.Description, Argv: plain.Argv, Cwd: plain.Cwd, TimeoutSeconds: plain.TimeoutSeconds, Prerequisites: []Prerequisite{}}) != FallbackDigest(plain) {
		t.Fatal("absent prerequisites must digest as an empty array, and differ from declared ones")
	}
	e := m.Fallback.Exercise()
	if !e.RunIsolated || e.Kind != "script" || e.ID != FallbackSubjectID || e.RetryPolicy != "operator_action_required" || !reflect.DeepEqual(e.Argv, m.Fallback.Argv) {
		t.Fatalf("projection = %+v", e)
	}
}

// TestFallbackReceiptBytesUnchanged keeps the receipt and kit digests of a
// manifest identical with and without a valid fallback, apart from the added
// fallback field (AC-11.8).
func TestFallbackReceiptBytesUnchanged(t *testing.T) {
	trees := map[string][]TreeEntry{"sample": fixtureTree()}
	base := parseV2(t, validManifestV2)
	with := parseV2(t, withFallback(validManifestV2, validFallbackYAML))
	a := Evaluate(base, eligibleContext(base), trees)
	b := Evaluate(with, eligibleContext(with), trees)
	if b.Fallback == nil {
		t.Fatal("no fallback field")
	}
	b.Fallback = nil
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Fatalf("receipt bytes changed:\n%s\n%s", ja, jb)
	}
	if strings.Contains(string(ja), "fallback") {
		t.Fatalf("receipt without a declaration names fallback: %s", ja)
	}
}

// TestCheckFallbackTree refuses tree shapes PathCheck cannot see.
func TestCheckFallbackTree(t *testing.T) {
	fresh := func() *Fallback {
		return &Fallback{Description: "d", Argv: []string{"./run.sh"}, Cwd: "tools", TimeoutSeconds: 1}
	}
	cases := map[string]struct {
		modes map[string]string
		ok    bool
	}{
		"committed":          {map[string]string{"tools": "040000", "tools/run.sh": "100755"}, true},
		"cwd is a file":      {map[string]string{"tools": "100644", "tools/run.sh": "100755"}, false},
		"symlink entrypoint": {map[string]string{"tools": "040000", "tools/run.sh": "120000"}, false},
		"uncommitted":        {map[string]string{"tools": "040000"}, false},
		"gitlink":            {map[string]string{"tools": "040000", "tools/run.sh": "160000"}, false},
	}
	for name, tt := range cases {
		f := fresh()
		err := CheckFallbackTree(f, func(p string) (string, bool) { m, ok := tt.modes[p]; return m, ok })
		if (err == nil) != tt.ok || (len(f.Diagnostics) == 0) != tt.ok {
			t.Fatalf("%s: err=%v diagnostics=%v", name, err, f.Diagnostics)
		}
	}
	if err := CheckFallbackTree(nil, nil); err != nil {
		t.Fatal(err)
	}
}
