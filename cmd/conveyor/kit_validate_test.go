package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const cliKitManifest = `schema_version: 1
kits:
  - id: sample
    name: Sample
    version: "1"
    path: kits/sample
    governing_pins:
      requirements: [{document_id: req-sample, version: 1}]
    exercises:
      - id: observe
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: .
        timeout_seconds: 10
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
`

func kitCLIRepo(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("init", "-q")
	git("config", "user.name", "Fixture")
	git("config", "user.email", "fixture@example.invalid")
	for _, dir := range []string{".conveyor/kits", "kits/sample"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	manifest := filepath.Join(root, ".conveyor/kits/manifest.yaml")
	if err := os.WriteFile(manifest, []byte(cliKitManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kits/sample/check.sh"), []byte("#!/bin/sh\nexit 97\n"), 0700); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-qm", "fixture")
	return root, manifest
}
func runKitCLI(t *testing.T, args ...string) (verification.SelectionReceipt, error) {
	t.Helper()
	cmd := kitCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(append([]string{"validate"}, args...))
	err := cmd.Execute()
	var receipt verification.SelectionReceipt
	if decodeErr := json.Unmarshal(out.Bytes(), &receipt); decodeErr != nil {
		t.Fatalf("receipt: %s %v (command %v)", out.String(), decodeErr, err)
	}
	return receipt, err
}
func TestKitValidateOffline(t *testing.T) {
	root, _ := kitCLIRepo(t)
	t.Setenv("CONVEYOR_SERVER", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	r, err := runKitCLI(t, root, "--pin", "requirement:req-sample:1")
	if err != nil || len(r.Kits) != 1 || r.Kits[0].Eligibility != "eligible" || len(r.Kits[0].Digest) != 64 || len(r.SourceRevision) != 40 || !strings.HasPrefix(r.ManifestRevision, "working-tree:sha256:") {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = runKitCLI(t, root, "--stage", "review", "--pin", "requirement:req-sample:1")
	if err != nil || r.Kits[0].Eligibility != "ineligible" {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = runKitCLI(t, root)
	if err != nil || r.Kits[0].Reasons[0].Code != "pin_not_authoritative" {
		t.Fatalf("%+v %v", r, err)
	}
	// A newer authoritative version keeps the kit eligible and prints the
	// pin_version_drift warning with both versions (component-verification-kit-contract
	// invariant 12; DEC-111(1)).
	r, err = runKitCLI(t, root, "--pin", "requirement:req-sample:3")
	if err != nil || r.Kits[0].Eligibility != "eligible" || len(r.Kits[0].Reasons) != 1 || r.Kits[0].Reasons[0].Code != "pin_version_drift" || r.Kits[0].Reasons[0].Pin.Version != 1 || r.Kits[0].Reasons[0].Message != "requirement req-sample: kit pins v1, authoritative v3" {
		t.Fatalf("drift: %+v %v", r, err)
	}
	if r.Invalid() {
		t.Fatal("drift warning made the receipt invalid")
	}
}
func TestKitValidateInvalidReceipt(t *testing.T) {
	root, manifest := kitCLIRepo(t)
	if err := os.WriteFile(manifest, []byte(strings.Replace(cliKitManifest, "retry_policy: safe_to_replay", "retry_policy: always", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := runKitCLI(t, manifest)
	if err == nil || !r.Invalid() || r.Kits[0].Eligibility != "invalid" {
		t.Fatalf("%+v %v", r, err)
	}
	if err := os.WriteFile(manifest, []byte("kits: ["), 0600); err != nil {
		t.Fatal(err)
	}
	r, err = runKitCLI(t, manifest)
	if err == nil || !r.Invalid() {
		t.Fatalf("%+v %v", r, err)
	}
	if err := os.WriteFile(manifest, []byte(cliKitManifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kits/sample/check.sh"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err = runKitCLI(t, manifest)
	if err == nil || !r.Invalid() {
		t.Fatalf("dirty kit: %+v %v", r, err)
	}
}

// Schema 2 (component-verification-kit-contract) validates offline
// and reports description diagnostics as invalid entries.
func TestKitValidateSchema2(t *testing.T) {
	root, manifest := kitCLIRepo(t)
	v2 := strings.NewReplacer(
		"schema_version: 1", "schema_version: 2",
		"    name: Sample\n", "    name: Sample\n    description: Runs the sample check script.\n",
		"      - id: observe\n", "      - id: observe\n        description: Exits with the fixture status.\n",
		"required_assertions: []", "required_assertions: [{id: exits-cleanly, description: The check script exits with status zero.}]",
	).Replace(cliKitManifest)
	if err := os.WriteFile(manifest, []byte(v2), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := runKitCLI(t, root, "--pin", "requirement:req-sample:1")
	if err != nil || len(r.Kits) != 1 || r.Kits[0].Eligibility != "eligible" || len(r.Kits[0].Digest) != 64 {
		t.Fatalf("schema 2: %+v %v", r, err)
	}
	for _, tc := range []struct{ old, new, want string }{
		{"    description: Runs the sample check script.\n", "", "kits[0].description"},
		{"description: The check script exits with status zero.", "description: \"\"", "required_assertions[0].description"},
		{"[{id: exits-cleanly, description: The check script exits with status zero.}]", "[exits-cleanly]", "required_assertions[0]"},
	} {
		if err := os.WriteFile(manifest, []byte(strings.Replace(v2, tc.old, tc.new, 1)), 0600); err != nil {
			t.Fatal(err)
		}
		r, err := runKitCLI(t, root, "--pin", "requirement:req-sample:1")
		if err == nil || !r.Invalid() || r.Kits[0].Eligibility != "invalid" || !strings.Contains(fmt.Sprint(r.Kits[0].Reasons), tc.want) {
			t.Fatalf("%s: %+v %v", tc.want, r, err)
		}
	}
}
func TestKitValidatePins(t *testing.T) {
	for _, pin := range []string{"req-sample:1", "unknown:req:1", "requirement::1", "requirement:req:0", "requirement:req:no"} {
		if _, err := parseKitPins([]string{pin}); err == nil {
			t.Fatal(pin)
		}
	}
	if _, err := parseKitPins([]string{"requirement:req:1", "requirement:req:2"}); err == nil {
		t.Fatal("conflicting pins accepted")
	}
	pins, err := parseKitPins([]string{"requirement:req:1", "system_design:component:2"})
	if err != nil || len(pins) != 2 {
		t.Fatal(pins, err)
	}
	cmd := kitCmd()
	cmd.SetArgs([]string{"validate"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("missing path accepted")
	}
}

func TestKitValidateIgnoredFilesAndDraftIdentity(t *testing.T) {
	root, manifest := kitCLIRepo(t)
	first, err := runKitCLI(t, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("# draft annotation\n"+cliKitManifest), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := runKitCLI(t, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if first.ManifestRevision == next.ManifestRevision || first.SourceRevision != next.SourceRevision || first.Kits[0].Digest != next.Kits[0].Digest {
		t.Fatalf("draft/tree identity confused: %+v %+v", first, next)
	}
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("kits/sample/ignored.sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "kits/sample/ignored.sh"), []byte("untracked input"), 0600); err != nil {
		t.Fatal(err)
	}
	receipt, err := runKitCLI(t, manifest)
	if err == nil || !receipt.Invalid() {
		t.Fatalf("ignored file admitted: %+v %v", receipt, err)
	}
}

func TestKitValidateFallback(t *testing.T) {
	baseV2 := strings.NewReplacer(
		"schema_version: 1", "schema_version: 2",
		"    name: Sample\n", "    name: Sample\n    description: Runs the sample check script.\n",
		"      - id: observe\n", "      - id: observe\n        description: Exits with the fixture status.\n",
		"required_assertions: []", "required_assertions: [{id: exits-cleanly, description: The check script exits with status zero.}]",
	).Replace(cliKitManifest)

	git := func(t *testing.T, root string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	setup := func(t *testing.T) (string, string, string) {
		t.Helper()
		root, manifest := kitCLIRepo(t)
		for _, dir := range []string{"scripts", "tools/sub", "real_tools/sub"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, file := range []string{"scripts/fallback.sh", "tools/run.sh", "tools/sub/keep.txt", "real_tools/run.sh", "real_tools/sub/keep.txt", "filecwd"} {
			if err := os.WriteFile(filepath.Join(root, file), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("fallback.sh", filepath.Join(root, "scripts/committed-link.sh")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("tools", filepath.Join(root, "committed-linkdir")); err != nil {
			t.Fatal(err)
		}
		git(t, root, "add", "scripts", "tools", "real_tools", "filecwd")
		git(t, root, "commit", "-qm", "fallback fixtures")
		// Ignored build outputs in root and subdir must not break valid fallback validation.
		if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("build/\ntools/*.out\nignored_dir/\nscripts/ignored.sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{"build", "ignored_dir"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		for _, file := range []string{"build/out.bin", "tools/ignored.out", "ignored_dir/run.sh", "scripts/ignored.sh"} {
			if err := os.WriteFile(filepath.Join(root, file), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(manifest, []byte(baseV2), 0o600); err != nil {
			t.Fatal(err)
		}
		baseReceipt, err := runKitCLI(t, root, "--pin", "requirement:req-sample:1")
		if err != nil || len(baseReceipt.Kits) != 1 || baseReceipt.Kits[0].Eligibility != "eligible" {
			t.Fatalf("base receipt: %+v %v", baseReceipt, err)
		}
		return root, manifest, baseReceipt.Kits[0].Digest
	}
	writeFallback := func(t *testing.T, manifest, argv, cwd string) {
		t.Helper()
		content := baseV2 + fmt.Sprintf("fallback:\n  description: Runs fallback check.\n  argv: %s\n  cwd: %s\n  timeout_seconds: 60\n", argv, cwd)
		if err := os.WriteFile(manifest, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("same digest as TestFallbackDigestGolden", func(t *testing.T) {
		root, manifest, _ := setup(t)
		const fallback = `fallback:
  description: Runs the repository's unit tests for the changed packages.
  argv: [./scripts/fallback.sh, --changed]
  cwd: .
  timeout_seconds: 600
  prerequisites:
    - id: go
      kind: executable
      environment_binding: GO
`
		if err := os.WriteFile(manifest, []byte(baseV2+fallback), 0o600); err != nil {
			t.Fatal(err)
		}
		const want = "e76b0d30c83b5d0ab504a7d039da3677f46c9b04328bc4e9075e2981bc9023a5"
		r, err := runKitCLI(t, root)
		if err != nil || r.Invalid() || r.Fallback == nil || r.Fallback.Digest != want {
			t.Fatalf("fallback = %+v, want digest %s; error = %v", r.Fallback, want, err)
		}
	})

	t.Run("valid script and PATH invocations", func(t *testing.T) {
		root, manifest, kitDigest := setup(t)
		for _, tc := range []struct {
			name, argv, cwd string
		}{
			{"committed script at root", "[./scripts/fallback.sh]", "."},
			{"committed script in subdir", "[./run.sh]", "tools"},
			{"PATH at root", "[go, test, ./...]", "."},
			{"PATH in committed subdir", "[go, test, ./...]", "tools"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				writeFallback(t, manifest, tc.argv, tc.cwd)
				r, err := runKitCLI(t, root)
				if err != nil || r.Invalid() || r.Fallback == nil || r.Fallback.State != verification.FallbackSelected || len(r.Fallback.Digest) != 64 {
					t.Fatalf("selected: %+v %v", r, err)
				}
				r, err = runKitCLI(t, root, "--pin", "requirement:req-sample:1")
				if err != nil || r.Invalid() || r.Fallback == nil || r.Fallback.State != verification.FallbackStandby || r.Kits[0].Digest != kitDigest {
					t.Fatalf("standby: %+v %v", r, err)
				}
			})
		}
	})

	t.Run("refusals keep kit digest intact", func(t *testing.T) {
		cases := []struct {
			name    string
			argv    string
			cwd     string
			prepare func(t *testing.T, root string)
		}{
			{
				name: "ignored script",
				argv: "[./scripts/ignored.sh]",
				cwd:  ".",
			},
			{
				name: "script inside ignored directory",
				argv: "[./ignored_dir/run.sh]",
				cwd:  ".",
			},
			{
				name: "untracked script",
				argv: "[./scripts/untracked.sh]",
				cwd:  ".",
				prepare: func(t *testing.T, root string) {
					if err := os.WriteFile(filepath.Join(root, "scripts/untracked.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "staged uncommitted script",
				argv: "[./scripts/staged.sh]",
				cwd:  ".",
				prepare: func(t *testing.T, root string) {
					if err := os.WriteFile(filepath.Join(root, "scripts/staged.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
						t.Fatal(err)
					}
					git(t, root, "add", "scripts/staged.sh")
				},
			},
			{
				name: "modified committed script",
				argv: "[./scripts/fallback.sh]",
				cwd:  ".",
				prepare: func(t *testing.T, root string) {
					if err := os.WriteFile(filepath.Join(root, "scripts/fallback.sh"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "committed symlink script",
				argv: "[./scripts/committed-link.sh]",
				cwd:  ".",
			},
			{
				name: "uncommitted symlink script",
				argv: "[./scripts/uncommitted-link.sh]",
				cwd:  ".",
				prepare: func(t *testing.T, root string) {
					if err := os.Symlink("fallback.sh", filepath.Join(root, "scripts/uncommitted-link.sh")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "committed symlink parent of script",
				argv: "[./committed-linkdir/run.sh]",
				cwd:  ".",
			},
			{
				name: "committed symlink cwd with script",
				argv: "[./run.sh]",
				cwd:  "committed-linkdir",
			},
			{
				name: "committed symlink cwd with PATH",
				argv: "[go, test]",
				cwd:  "committed-linkdir",
			},
			{
				name: "working-tree symlink replacing committed dir cwd with PATH",
				argv: "[go, test]",
				cwd:  "tools",
				prepare: func(t *testing.T, root string) {
					if err := os.RemoveAll(filepath.Join(root, "tools")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("real_tools", filepath.Join(root, "tools")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "working-tree symlink ancestor of cwd with PATH",
				argv: "[go, test]",
				cwd:  "tools/sub",
				prepare: func(t *testing.T, root string) {
					if err := os.RemoveAll(filepath.Join(root, "tools")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("real_tools", filepath.Join(root, "tools")); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "committed file cwd with PATH",
				argv: "[go, test]",
				cwd:  "filecwd",
			},
			{
				name: "committed file cwd with script",
				argv: "[./run.sh]",
				cwd:  "filecwd",
			},
			{
				name: "working-tree file replacing committed dir cwd with PATH",
				argv: "[go, test]",
				cwd:  "tools",
				prepare: func(t *testing.T, root string) {
					if err := os.RemoveAll(filepath.Join(root, "tools")); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, "tools"), []byte("not a dir"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "ignored dir cwd with PATH",
				argv: "[go, test]",
				cwd:  "ignored_dir",
			},
			{
				name: "uncommitted dir cwd with PATH",
				argv: "[go, test]",
				cwd:  "untracked_dir",
				prepare: func(t *testing.T, root string) {
					if err := os.MkdirAll(filepath.Join(root, "untracked_dir"), 0o755); err != nil {
						t.Fatal(err)
					}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root, manifest, kitDigest := setup(t)
				if tc.prepare != nil {
					tc.prepare(t, root)
				}
				writeFallback(t, manifest, tc.argv, tc.cwd)
				r, err := runKitCLI(t, root, "--pin", "requirement:req-sample:1")
				if err == nil || !r.Invalid() || r.Fallback == nil || r.Fallback.State != verification.FallbackInvalid {
					t.Fatalf("expected invalid fallback: %+v %v", r, err)
				}
				if len(r.Kits) != 1 || r.Kits[0].Eligibility != "eligible" || r.Kits[0].Digest != kitDigest {
					t.Fatalf("kit receipt changed under invalid fallback: %+v", r.Kits)
				}
			})
		}
	})
}
