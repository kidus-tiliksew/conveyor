// Package kitisolation holds one broken verification kit in each shape that a
// repository can commit, beside two valid kits. Discovery, preparation, the
// kit list, local validation and the runner test the same shapes, so a
// difference between two of them shows as a failing case.
package kitisolation

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"
)

// Requirement is the document that every kit pins at version 1.
const Requirement = "req-isolated"

// GoodA and GoodB are the valid kits. They stand before and after the broken
// kit in the manifest and in tree order.
const (
	GoodA  = "a-good"
	Broken = "broken"
	GoodB  = "c-good"
)

// Digests of the two valid kits with Script as their check. They were computed
// before kits were isolated, so they also prove that a valid kit keeps its
// digest.
var Digests = map[string]string{
	GoodA: "ab2437a5603fb64955c3bb098c387bc720a3d3dbfd01928f98737da6af2145f9",
	GoodB: "ded828c1912a7ac02320747f91d3aa197da64909722c0e52468d8d599e7bc3dd",
}

// Script is the committed check of every kit unless a test needs its own.
const Script = "#!/bin/sh\nexit 0\n"

// File is one committed entry. Body is the text of a file or the target of a
// symlink. A gitlink has no body.
type File struct{ Path, Mode, Body string }

// OID is the object ID that Git gives the entry.
func (f File) OID() string {
	if f.Mode == "160000" {
		return strings.Repeat("9", 40)
	}
	sum := sha1.Sum([]byte(fmt.Sprintf("blob %d\x00%s", len(f.Body), f.Body)))
	return hex.EncodeToString(sum[:])
}

func file(p string) File         { return File{p, "100755", Script} }
func link(p, target string) File { return File{p, "120000", target} }
func gitlink(p string) File      { return File{Path: p, Mode: "160000"} }

// Shape is one way to break a kit.
type Shape struct {
	Name string
	// Kit is the manifest entry of the broken kit.
	Kit string
	// Files are the entries of the broken kit, and what they need elsewhere.
	Files []File
	// Field and Cause are parts of the path and the message of the diagnostic
	// that names the problem.
	Field, Cause string
	// DigestOnly marks a problem that only the digest refuses, so discovery
	// itself stays present.
	DigestOnly bool
	// NoCheckout marks an entry that a file system cannot hold.
	NoCheckout bool
}

// Kit renders one manifest entry.
func Kit(id, folder string) string {
	return fmt.Sprintf(`  - id: %s
    name: Kit %s
    description: Exercises the %s fixture.
    version: "1"
    path: %s
    governing_pins:
      requirements: [{document_id: %s, version: 1}]
      system_designs: []
    exercises:
      - id: check
        description: Runs the fixture check.
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: "."
        timeout_seconds: 30
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
`, id, id, id, folder, Requirement)
}

// Manifest renders a manifest over the given entries.
func Manifest(kits ...string) string { return "schema_version: 2\nkits:\n" + strings.Join(kits, "") }

// Target4097 is one byte too long to follow, and it would otherwise resolve to
// the kit's own check. Target4096 is the longest target that is followed.
var (
	Target4097 = strings.Repeat("./", 2043) + ".//check.sh"
	Target4096 = strings.Repeat("./", 2044) + "check.sh"
)

// Shapes returns every broken kit.
func Shapes() []Shape {
	folder := "kits/" + Broken
	kit := Kit(Broken, folder)
	check := file(folder + "/check.sh")
	path1 := "manifest.kits[1].path"
	return []Shape{
		{Name: "field", Kit: strings.Replace(kit, "kind: script", "kind: robot", 1), Files: []File{check}, Field: "manifest.kits[1].exercises[0].kind", Cause: "unknown exercise kind"},
		{Name: "unknown-field", Kit: kit + "    surprise: true\n", Files: []File{check}, Field: "manifest.kits[1].surprise", Cause: "unknown field"},
		{Name: "duplicate-exercise", Kit: kit + kit[strings.Index(kit, "      - id: check"):], Files: []File{check}, Field: "manifest.kits[1].exercises[1].id", Cause: "missing or duplicate exercise ID"},
		{Name: "unsafe-path", Kit: Kit(Broken, "../outside"), Field: path1, Cause: `path traversal "../outside"`},
		{Name: "missing-folder", Kit: Kit(Broken, "kits/absent"), Field: path1, Cause: `"kits/absent": the commit has no such kit folder`},
		{Name: "escape", Kit: kit, Files: []File{check, link(folder+"/link", "../"+GoodA+"/check.sh")}, Field: path1, Cause: `"kits/broken/link": path escapes the kit folder`},
		{Name: "escape-repository", Kit: kit, Files: []File{check, link(folder+"/link", "../../../outside.sh")}, Field: path1, Cause: `"kits/broken/link": path escapes the kit folder`},
		// As text, the target below is the harmless kits/broken/x/outside.sh.
		// Followed step by step, x/up is the kit folder, so the target is
		// kits/outside.sh.
		{Name: "escape-through-link", Kit: kit, Files: []File{check, file(folder + "/x/outside.sh"), link(folder+"/x/up", ".."), link(folder+"/link", "x/up/../outside.sh")}, Field: path1, Cause: `"kits/broken/link": path escapes the kit folder`},
		// Both detours end inside the kit, but the way there needs folders that
		// the digest does not cover.
		{Name: "detour", Kit: kit, Files: []File{check, link(folder+"/link", "../"+GoodB+"/../"+Broken+"/check.sh")}, Field: path1, Cause: `"kits/broken/link": path escapes the kit folder`},
		{Name: "detour-self", Kit: kit, Files: []File{check, link(folder+"/link", "../"+Broken+"/check.sh")}, Field: path1, Cause: `"kits/broken/link": path escapes the kit folder`},
		{Name: "absolute", Kit: kit, Files: []File{check, link(folder+"/link", "/check.sh")}, Field: path1, Cause: `"kits/broken/link": symlink has an absolute target`},
		{Name: "cycle", Kit: kit, Files: []File{check, link(folder+"/link", "other"), link(folder+"/other", "link")}, Field: path1, Cause: `"kits/broken/link": symlink cycle`},
		{Name: "dangling", Kit: kit, Files: []File{check, link(folder+"/link", "absent.sh")}, Field: path1, Cause: `"kits/broken/link": "kits/broken/absent.sh" is missing from the commit`},
		{Name: "oversize", Kit: kit, Files: []File{check, link(folder+"/link", Target4097)}, Field: path1, Cause: `"kits/broken/link": symlink target exceeds 4096 bytes`, NoCheckout: true},
		{Name: "gitlink", Kit: kit, Files: []File{check, gitlink(folder + "/vendor")}, Field: path1, Cause: `"kits/broken/vendor": gitlink is not supported in a kit folder`},
		{Name: "root-link", Kit: kit, Files: []File{link(folder, "../vault"), file("vault/check.sh")}, Field: path1, Cause: `"kits/broken": symlink in the kit path`},
		{Name: "root-above-link", Kit: Kit(Broken, "alias/inner"), Files: []File{link("alias", "vault"), file("vault/inner/check.sh")}, Field: path1, Cause: `"alias": symlink in the kit path`},
		{Name: "root-gitlink", Kit: kit, Files: []File{gitlink(folder)}, Field: path1, Cause: `"kits/broken": gitlink in the kit path`},
		{Name: "root-above-gitlink", Kit: Kit(Broken, "module/inner"), Files: []File{gitlink("module")}, Field: path1, Cause: `"module": gitlink in the kit path`},
		{Name: "file-name", Kit: kit, Files: []File{check, file(folder + "/odd:name")}, Field: "tree." + Broken, Cause: "odd:name", DigestOnly: true},
	}
}

// writeKit is the broken kit's entry with one declared write destination.
func writeKit(destination string) string {
	return strings.Replace(Kit(Broken, "kits/"+Broken), "        required_assertions:", "        permissions: [{kind: filesystem_write, path: "+destination+"}]\n        required_assertions:", 1)
}

// ValidShapes returns kits that stay valid although they hold links: a declared
// output that does not exist yet below a link to a folder, and a parent step
// that stays inside the kit. They stand in the place of the broken kit.
func ValidShapes() []Shape {
	folder := "kits/" + Broken
	check, keep := file(folder+"/check.sh"), file(folder+"/out/.keep")
	return []Shape{
		{Name: "new-output-below-link", Kit: writeKit("latest/result.json"), Files: []File{check, keep, link(folder+"/latest", "out")}},
		{Name: "new-output-below-chain", Kit: writeKit("latest/run/result.json"), Files: []File{check, keep, link(folder+"/latest", "sub/next"), link(folder+"/sub/next", "../out")}},
		{Name: "parent-step-inside", Kit: Kit(Broken, folder), Files: []File{check, link(folder+"/sub/link", "../check.sh")}},
	}
}

// RefusedOutputs returns kits whose declared output can never exist, because it
// lies below a link that leads to no folder, or below a file. Field names the
// declaration. The kits without a dangling link hold no other problem.
func RefusedOutputs() []Shape {
	folder := "kits/" + Broken
	check, field := file(folder+"/check.sh"), "manifest.kits[1].exercises[0].permissions[0].path"
	return []Shape{
		{Name: "output-at-dangling-link", Kit: writeKit("latest"), Files: []File{check, link(folder+"/latest", "absent")}, Field: field, Cause: `"kits/broken/absent" is missing from the commit`},
		{Name: "output-below-dangling-link", Kit: writeKit("latest/result.json"), Files: []File{check, link(folder+"/latest", "absent")}, Field: field, Cause: `"kits/broken/absent" is missing from the commit`},
		{Name: "output-below-dangling-chain", Kit: writeKit("latest/result.json"), Files: []File{check, link(folder+"/latest", "next"), link(folder+"/next", "absent")}, Field: field, Cause: `"kits/broken/absent" is missing from the commit`},
		{Name: "output-below-file-link", Kit: writeKit("latest/result.json"), Files: []File{check, link(folder+"/latest", "check.sh")}, Field: field, Cause: `"kits/broken/check.sh" is a file, and the link needs a folder there`},
		{Name: "output-below-file-behind-link", Kit: writeKit("latest/report/result.json"), Files: []File{check, file(folder + "/out/report"), link(folder+"/latest", "out")}, Field: field, Cause: `"kits/broken/out/report" is a file, and the path goes on below it`},
		{Name: "output-below-file", Kit: writeKit("check.sh/result.json"), Files: []File{check}, Field: field, Cause: `"kits/broken/check.sh" is a file, and the path goes on below it`},
	}
}

// Files returns the whole commit for a manifest: both valid kits, the manifest,
// a file beside the kits that no kit may reach, and extra. The first valid kit
// holds links that stay inside its folder.
func Files(manifest, script string, extra ...File) []File {
	a, c := "kits/"+GoodA, "kits/"+GoodB
	files := []File{
		{".conveyor/kits/manifest.yaml", "100644", manifest},
		{a + "/check.sh", "100755", script},
		link(a+"/latest", "check.sh"),
		link(a+"/sub/up", "../latest"),
		{c + "/check.sh", "100755", script},
		file("kits/outside.sh"),
	}
	files = append(files, extra...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files
}

// Commit returns the commit that holds the shape between the valid kits.
func (s Shape) Commit(script string) []File {
	return Files(Manifest(Kit(GoodA, "kits/"+GoodA), s.Kit, Kit(GoodB, "kits/"+GoodB)), script, s.Files...)
}

// Clean returns the commit whose manifest holds only the valid kits.
func Clean(script string) []File {
	return Files(Manifest(Kit(GoodA, "kits/"+GoodA), Kit(GoodB, "kits/"+GoodB)), script)
}

// Listing returns the commit as GitHub's recursive tree answer lists it, with
// every folder.
func Listing(files []File) []map[string]string {
	out := []map[string]string{}
	seen := map[string]bool{".": true}
	for _, f := range files {
		for above := path.Dir(f.Path); !seen[above]; above = path.Dir(above) {
			seen[above] = true
			out = append(out, map[string]string{"path": above, "mode": "040000", "type": "tree", "sha": strings.Repeat("7", 40)})
		}
		kind := "blob"
		if f.Mode == "160000" {
			kind = "commit"
		}
		out = append(out, map[string]string{"path": f.Path, "mode": f.Mode, "type": kind, "sha": f.OID()})
	}
	return out
}
