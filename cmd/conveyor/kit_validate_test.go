package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/testsupport/kitisolation"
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

// isolationGit runs Git on a fixture repository with stdin.
func isolationGit(t *testing.T, root, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

// isolationCommit replaces the repository's content with files in one commit
// and checks it out. It writes Git objects directly, because no file system
// holds every shape. checkout is false for a commit that cannot be checked out.
func isolationCommit(t *testing.T, root string, files []kitisolation.File, checkout bool) {
	t.Helper()
	var index strings.Builder
	written := map[string]bool{}
	for _, f := range files {
		if f.Mode != "160000" && !written[f.OID()] {
			written[f.OID()] = true
			if oid := isolationGit(t, root, f.Body, "hash-object", "-w", "--stdin"); oid != f.OID() {
				t.Fatalf("%s has object ID %s, want %s", f.Path, oid, f.OID())
			}
		}
		fmt.Fprintf(&index, "%s %s\t%s\n", f.Mode, f.OID(), f.Path)
	}
	isolationGit(t, root, "", "read-tree", "--empty")
	isolationGit(t, root, index.String(), "update-index", "--index-info")
	isolationGit(t, root, "", "commit", "-qm", "isolated kits")
	if checkout {
		isolationGit(t, root, "", "reset", "-q", "--hard")
		isolationGit(t, root, "", "clean", "-fdq")
		if status := isolationGit(t, root, "", "status", "--porcelain"); status != "" {
			t.Fatalf("fixture checkout is not clean: %s", status)
		}
		return
	}
	// The manifest is what the command reads from the checkout, and the valid
	// kits must be clean.
	isolationGit(t, root, "", "checkout-index", "-qf", "--", ".conveyor/kits/manifest.yaml")
	for _, f := range files {
		if len(f.Body) < 4096 && f.Mode != "160000" {
			isolationGit(t, root, "", "checkout-index", "-qf", "--", f.Path)
		}
	}
}

// TestKitValidateIsolatedEntries: a broken kit is invalid by itself, with the
// cause that forge discovery gives, and the command still fails. The valid kits
// keep the digests that discovery computes for the same commit.
func TestKitValidateIsolatedEntries(t *testing.T) {
	pin := "requirement:" + kitisolation.Requirement + ":1"
	siblings := func(t *testing.T, r verification.SelectionReceipt) {
		t.Helper()
		for id, digest := range kitisolation.Digests {
			found := false
			for _, kit := range r.Kits {
				found = found || kit.KitID == id && kit.Eligibility == "eligible" && kit.Digest == digest
			}
			if !found {
				t.Fatalf("valid kit %s did not keep digest %s: %+v", id, digest, r)
			}
		}
	}
	cause := func(kit verification.KitReceipt, field, text string) bool {
		for _, reason := range kit.Reasons {
			if reason.Code == "invalid_entry" && reason.Path == field && strings.Contains(reason.Message, text) {
				return kit.Eligibility == "invalid" && kit.Digest == ""
			}
		}
		return false
	}
	t.Run("clean", func(t *testing.T) {
		root, _ := kitCLIRepo(t)
		isolationCommit(t, root, kitisolation.Clean(kitisolation.Script), true)
		r, err := runKitCLI(t, root, "--pin", pin)
		if err != nil || r.Invalid() || len(r.Kits) != 2 {
			t.Fatalf("clean control: %+v %v", r, err)
		}
		siblings(t, r)
	})
	for _, shape := range kitisolation.Shapes() {
		t.Run(shape.Name, func(t *testing.T) {
			root, _ := kitCLIRepo(t)
			isolationCommit(t, root, shape.Commit(kitisolation.Script), !shape.NoCheckout)
			r, err := runKitCLI(t, root, "--pin", pin)
			if err == nil {
				t.Fatalf("command succeeds with an invalid kit: %+v", r)
			}
			if !errors.Is(err, errKitInvalidEntries) || len(r.Diagnostics) != 0 || len(r.Kits) != 3 {
				t.Fatalf("receipt = %+v %v", r, err)
			}
			siblings(t, r)
			if !cause(r.Kits[1], shape.Field, shape.Cause) {
				t.Fatalf("missing cause %s %q: %+v", shape.Field, shape.Cause, r.Kits[1])
			}
		})
	}
	for _, shape := range kitisolation.ValidShapes() {
		t.Run("valid/"+shape.Name, func(t *testing.T) {
			root, _ := kitCLIRepo(t)
			isolationCommit(t, root, shape.Commit(kitisolation.Script), true)
			r, err := runKitCLI(t, root, "--pin", pin)
			if err != nil || len(r.Kits) != 3 || r.Kits[1].Eligibility != "eligible" {
				t.Fatalf("valid kit refused: %+v %v", r, err)
			}
			siblings(t, r)
		})
	}
	for _, shape := range kitisolation.RefusedOutputs() {
		t.Run("refused/"+shape.Name, func(t *testing.T) {
			root, _ := kitCLIRepo(t)
			isolationCommit(t, root, shape.Commit(kitisolation.Script), true)
			// The checkout itself refuses this path, in its own words.
			r, err := runKitCLI(t, root, "--pin", pin)
			if !errors.Is(err, errKitInvalidEntries) || len(r.Kits) != 3 || !cause(r.Kits[1], shape.Field, "") {
				t.Fatalf("output accepted: %+v %v", r, err)
			}
			siblings(t, r)
		})
	}
	t.Run("dirty", func(t *testing.T) {
		root, _ := kitCLIRepo(t)
		shape := kitisolation.Shape{Kit: kitisolation.Kit(kitisolation.Broken, "kits/broken"), Files: []kitisolation.File{{Path: "kits/broken/check.sh", Mode: "100755", Body: kitisolation.Script}}}
		isolationCommit(t, root, shape.Commit(kitisolation.Script), true)
		if r, err := runKitCLI(t, root, "--pin", pin); err != nil || r.Kits[1].Eligibility != "eligible" {
			t.Fatalf("control: %+v %v", r, err)
		}
		if err := os.WriteFile(filepath.Join(root, "kits/broken/new.sh"), []byte("draft"), 0600); err != nil {
			t.Fatal(err)
		}
		r, err := runKitCLI(t, root, "--pin", pin)
		if !errors.Is(err, errKitInvalidEntries) || !cause(r.Kits[1], "manifest.kits[1].path", "uncommitted files") {
			t.Fatalf("dirty kit: %+v %v", r, err)
		}
		siblings(t, r)
	})
	t.Run("read", func(t *testing.T) {
		// A Git object that cannot be read is no fault of a kit, also when
		// another kit has a real one. The command names no kit then.
		for _, name := range []string{"escape", "gitlink"} {
			root, _ := kitCLIRepo(t)
			for _, shape := range kitisolation.Shapes() {
				if shape.Name == name {
					isolationCommit(t, root, shape.Commit(kitisolation.Script), true)
				}
			}
			if r, err := runKitCLI(t, root, "--pin", pin); !errors.Is(err, errKitInvalidEntries) || len(r.Kits) != 3 {
				t.Fatalf("control: %+v %v", r, err)
			}
			latest := kitisolation.File{Path: "kits/a-good/latest", Mode: "120000", Body: "check.sh"}.OID()
			if err := os.Remove(filepath.Join(root, ".git/objects", latest[:2], latest[2:])); err != nil {
				t.Fatal(err)
			}
			r, err := runKitCLI(t, root, "--pin", pin)
			if err == nil || errors.Is(err, errKitInvalidEntries) || !strings.Contains(err.Error(), "local git cat-file") || len(r.Kits) != 0 || len(r.Diagnostics) != 1 {
				t.Fatalf("%s: a failed read became a kit fault: %+v %v", name, r, err)
			}
		}
	})
}

// TestKitPathCheckMatchesCheckout compares the check of the committed tree with
// the check of the real checkout on one commit, for every kind of path part, in
// the last place and with more path after it. The two must agree. Where they
// differ, the committed tree check must be the stricter one, for the reason
// that the row names.
func TestKitPathCheckMatchesCheckout(t *testing.T) {
	const accepted, isNew, refused = "accepted", "new", "refused"
	const folder = "kits/" + kitisolation.Broken
	rows := []struct {
		kind, part string
		// last is the answer for the part in the last place, and below the
		// answer for a missing path after it.
		last, below string
		// stricter gives the reason why the checkout may accept more.
		stricter string
	}{
		{kind: "file", part: "check.sh", last: accepted, below: refused},
		{kind: "folder", part: "out", last: accepted, below: isNew},
		{kind: "missing", part: "absent", last: isNew, below: isNew},
		{kind: "link to a file", part: "to-file", last: accepted, below: refused},
		{kind: "link to a folder", part: "to-folder", last: accepted, below: isNew},
		{kind: "link to nothing", part: "to-nothing", last: refused, below: refused},
		{kind: "chain to a file", part: "chain-file", last: accepted, below: refused},
		{kind: "chain to a folder", part: "chain-folder", last: accepted, below: isNew},
		{kind: "chain to nothing", part: "chain-nothing", last: refused, below: refused},
		{kind: "link through a file", part: "through-file", last: refused, below: refused},
		{kind: "gitlink", part: "vendor", last: refused, below: refused, stricter: "a checkout holds an empty folder for a gitlink"},
		{kind: "link to a gitlink", part: "to-vendor", last: refused, below: refused, stricter: "a checkout holds an empty folder for a gitlink"},
		{kind: "link out of the kit", part: "leaves", last: refused, below: refused, stricter: "the checkout calls a missing path behind the link new, and its rule for outputs refuses the link itself"},
		{kind: "detour to a file", part: "detour-file", last: refused, below: refused, stricter: "the way back depends on folders that the digest does not cover"},
		{kind: "detour to a folder", part: "detour-folder", last: refused, below: refused, stricter: "the way back depends on folders that the digest does not cover"},
	}
	// The kit folder and its folder out hold the same parts. up leads from the
	// place to the folder that holds the kits.
	files := kitisolation.Files(kitisolation.Manifest(kitisolation.Kit(kitisolation.Broken, folder)), kitisolation.Script)
	for place, up := range map[string]string{folder: "..", folder + "/out": "../.."} {
		back := up + "/" + kitisolation.GoodB + "/../" + strings.TrimPrefix(place, "kits/")
		files = append(files,
			kitisolation.File{Path: place + "/check.sh", Mode: "100755", Body: kitisolation.Script},
			kitisolation.File{Path: place + "/out/.keep", Mode: "100644", Body: "kept"},
			kitisolation.File{Path: place + "/vendor", Mode: "160000"})
		for part, target := range map[string]string{
			"to-file": "check.sh", "to-folder": "out", "to-nothing": "gone", "to-vendor": "vendor",
			"chain-file": "to-file", "chain-folder": "to-folder", "chain-nothing": "to-nothing",
			"through-file": "check.sh/more", "leaves": up + "/" + kitisolation.GoodB, "detour-file": back + "/check.sh", "detour-folder": back + "/out",
		} {
			files = append(files, kitisolation.File{Path: place + "/" + part, Mode: "120000", Body: target})
		}
	}
	root, _ := kitCLIRepo(t)
	isolationCommit(t, root, files, true)
	checkout, err := verification.FilesystemPathCheck(root)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := localKitEntries(t.Context(), root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	tree := verification.NewIsolatedTree(entries, func(e verification.TreeEntry) ([]byte, error) {
		return localKitGit(t.Context(), root, "cat-file", "blob", e.BlobOID)
	})
	answer := func(check verification.PathCheck, p string) string {
		err := check(folder, folder+"/"+p)
		switch {
		case err == nil:
			return accepted
		case os.IsNotExist(err):
			return isNew
		}
		return refused
	}
	// allows runs the manifest rule for one declared path.
	allows := func(check verification.PathCheck, kind, p string) bool {
		kit := strings.Replace(kitisolation.Kit(kitisolation.Broken, folder), "        required_assertions:", "        permissions: [{kind: "+kind+", path: "+p+"}]\n        required_assertions:", 1)
		m, _ := verification.Parse(strings.NewReader(kitisolation.Manifest(kit)), check)
		for _, d := range m.Kits[0].Diagnostics {
			if d.Path != "manifest.kits[0].exercises[0].permissions[0].path" {
				t.Fatalf("%s %s: another field failed: %v", kind, p, d)
			}
		}
		return len(m.Kits[0].Diagnostics) == 0
	}
	seen := map[string]int{}
	for _, row := range rows {
		differs := false
		for _, place := range []string{"", "out/", "to-folder/", "chain-folder/"} {
			for after, want := range map[string]string{"": row.last, "/new": row.below, "/new/deeper": row.below} {
				p := place + row.part + after
				server, local := answer(tree.CheckPath, p), answer(checkout, p)
				seen[server]++
				if server != want {
					t.Errorf("%s at %s: the tree check says %s, want %s (the checkout says %s)", row.kind, p, server, want, local)
				}
				if server != local {
					differs = true
					if row.stricter == "" || server != refused {
						t.Errorf("%s at %s: the tree check says %s and the checkout says %s", row.kind, p, server, local)
					}
				}
				for kind, want := range map[string]bool{"filesystem_read": want == accepted, "filesystem_write": want != refused} {
					server, local := allows(tree.CheckPath, kind, p), allows(checkout, kind, p)
					if server != want {
						t.Errorf("%s at %s: %s allowed on the server: %t, want %t", row.kind, p, kind, server, want)
					}
					if server != local && (row.stricter == "" || server) {
						t.Errorf("%s at %s: %s allowed on the server: %t, in the checkout: %t", row.kind, p, kind, server, local)
					}
				}
			}
		}
		if differs != (row.stricter != "") {
			t.Errorf("%s: the checks differ: %t, but the row gives the reason %q", row.kind, differs, row.stricter)
		}
	}
	if err := tree.ReadFailure(); err != nil {
		t.Fatal(err)
	}
	if seen[accepted] == 0 || seen[isNew] == 0 || seen[refused] == 0 {
		t.Fatalf("the paths do not reach every answer: %v", seen)
	}
}

// The command and the server share one evaluator, so the same pins give the
// same answer. A criterion pin never stands in for its requirement, or the
// other way round.
func TestKitValidateCriterionPins(t *testing.T) {
	root, manifest := kitCLIRepo(t)
	criterion := strings.Replace(cliKitManifest, "requirements: [{document_id: req-sample, version: 1}]", "acceptance_criteria: [{document_id: req-sample, version: 2, acceptance_criterion_id: AC-1.2}]", 1)
	if err := os.WriteFile(manifest, []byte(criterion), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ pins, eligibility, reason string }{
		{"acceptance_criterion:req-sample:2:AC-1.2", "eligible", ""},
		{"requirement:req-sample:2 acceptance_criterion:req-sample:2:AC-1.2", "eligible", ""},
		{"acceptance_criterion:req-sample:3:AC-1.2", "eligible", "pin_version_drift"},
		{"acceptance_criterion:req-sample:1:AC-1.2", "ineligible", "pin_version_mismatch"},
		{"requirement:req-sample:2 acceptance_criterion:req-sample:2:AC-1.1", "ineligible", "pin_not_authoritative"},
		{"requirement:req-sample:2", "ineligible", "pin_not_authoritative"},
		{"acceptance_criterion:req-other:2:AC-1.2", "ineligible", "pin_not_authoritative"},
	} {
		args := []string{root}
		for _, pin := range strings.Fields(tc.pins) {
			args = append(args, "--pin", pin)
		}
		r, err := runKitCLI(t, args...)
		if err != nil || len(r.Kits) != 1 || r.Kits[0].Eligibility != tc.eligibility || (tc.reason == "") != (len(r.Kits[0].Reasons) == 0) {
			t.Errorf("%s: %+v %v", tc.pins, r, err)
			continue
		}
		if tc.reason != "" && (r.Kits[0].Reasons[0].Code != tc.reason || r.Kits[0].Reasons[0].Pin.AcceptanceCriterionID != "AC-1.2") {
			t.Errorf("%s: %+v", tc.pins, r.Kits[0].Reasons)
		}
	}
	for _, pins := range [][]string{
		{"acceptance_criterion:req:1"}, {"acceptance_criterion:req:1:"}, {"acceptance_criterion:req:1:REQ-1"}, {"acceptance_criterion::1:AC-1.1"}, {"acceptance_criterion:req:0:AC-1.1"},
		{"requirement:req:1:AC-1.1"}, {"acceptance_criterion:req:1:AC-1.1", "acceptance_criterion:req:2:AC-1.1"},
	} {
		if _, err := parseKitPins(pins); err == nil {
			t.Errorf("%v accepted", pins)
		}
	}
	if pins, err := parseKitPins([]string{"acceptance_criterion:req:1:AC-1.1", "acceptance_criterion:req:1:AC-1.2", "acceptance_criterion:other:1:AC-1.1"}); err != nil || len(pins) != 3 {
		t.Errorf("distinct criteria: %v %v", pins, err)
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
