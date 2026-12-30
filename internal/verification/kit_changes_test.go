package verification

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

const secondExercise = `      - id: refund
        stages: [verify]
        kind: script
        argv: ["./refund.sh"]
        cwd: "."
        timeout_seconds: 60
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: [refunded]
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
        evidence_outputs: []
        supports: []
`

// twoExercises declares the refund exercise after or before the first one.
func twoExercises(first bool) string {
	if first {
		return strings.Replace(validManifest, "    exercises:\n", "    exercises:\n"+secondExercise, 1)
	}
	return strings.Replace(validManifest, "    ui: ", secondExercise+"    ui: ", 1)
}

func snapshot(t *testing.T, manifest string, trees map[string][]TreeEntry) KitSnapshot {
	t.Helper()
	files := map[string]string{}
	for _, entry := range trees["sample"] {
		files["kits/sample/"+entry.Path] = entry.Mode + " " + entry.BlobOID
	}
	return commit(manifest, files)
}

// commit builds the snapshot of a commit from its manifest and all its files,
// the way discovery does.
func commit(manifest string, files map[string]string) KitSnapshot {
	s := KitSnapshot{Revision: strings.Repeat("1", 40), Files: files}
	if manifest == "" {
		return s
	}
	s.ManifestHash = fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
	s.Manifest, _ = Parse(strings.NewReader(manifest), nil)
	if s.Manifest == nil {
		return s
	}
	s.Trees = map[string][]TreeEntry{}
	for _, kit := range s.Manifest.Kits {
		entries := []TreeEntry{}
		for _, path := range slices.Sorted(maps.Keys(files)) {
			if name, inside := strings.CutPrefix(path, kit.Path+"/"); inside {
				mode, oid, _ := strings.Cut(files[path], " ")
				entries = append(entries, TreeEntry{mode, name, oid})
			}
		}
		s.Trees[kit.ID] = entries
	}
	return s
}

func sampleTree(edit func([]TreeEntry) []TreeEntry) map[string][]TreeEntry {
	entries := append(fixtureTree(), TreeEntry{"120000", "latest", strings.Repeat("d", 40)})
	if edit != nil {
		entries = edit(entries)
	}
	return map[string][]TreeEntry{"sample": entries}
}

func labels(changes []KitChange) []string {
	out := []string{}
	for _, c := range changes {
		label := c.Kind + " " + c.Name + " " + c.Change
		if c.RenamedTo != "" {
			label += " to " + c.RenamedTo
		}
		out = append(out, label)
	}
	return out
}

func compared(t *testing.T, base, head KitSnapshot, protection KitProtection) []KitChange {
	t.Helper()
	changes, err := KitComparison{Fork: base, Base: base, Head: head}.Compare(map[string]KitProtection{"sample": protection})
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

// case: req-verification-kits AC-12.1
func TestKitComparisonFindsEveryProtectedDifference(t *testing.T) {
	replace := func(old, new string) string {
		if !strings.Contains(validManifest, old) {
			t.Fatalf("the fixture has no %q", old)
		}
		return strings.Replace(validManifest, old, new, 1)
	}
	entry := func(i int, change func(*TreeEntry)) func([]TreeEntry) []TreeEntry {
		return func(entries []TreeEntry) []TreeEntry { change(&entries[i]); return entries }
	}
	other := strings.Repeat("e", 40)
	copyOfKit := strings.SplitN(validManifest, "kits:\n", 2)[1]
	for _, c := range []struct {
		name, manifest string
		tree           func([]TreeEntry) []TreeEntry
		want           []string
	}{
		{"unchanged", validManifest, nil, nil},
		{"formatting", "# note\n" + replace("timeout_seconds: 120", "timeout_seconds: 0x78"), nil, nil},
		{"new exercise after", twoExercises(false), nil, nil},
		{"new exercise before", twoExercises(true), nil, nil},
		{"new file", validManifest, func(e []TreeEntry) []TreeEntry { return append(e, TreeEntry{"100644", "data.json", other}) }, nil},
		{"new kit", validManifest + strings.Replace(strings.Replace(copyOfKit, "id: sample", "id: extra", 1), "kits/sample", "kits/extra", 1), nil, nil},
		{"pin", replace("{document_id: component-example, version: 2}", "{document_id: component-example, version: 3}"), nil, []string{"field governing_pins modified"}},
		{"kit path", replace("kits/sample", "kits/moved"), nil, []string{"field path modified", "file exercise.sh removed", "file index.html removed", "file latest removed"}},
		{"ui removed", replace("    ui: {argv: [\"./ui.sh\"], port: 8080, assets: [index.html]}\n", ""), nil, []string{"field ui removed"}},
		{"assertion", replace("required_assertions: [readable]", "required_assertions: [present]"), nil, []string{"exercise observe modified"}},
		{"command", replace("./exercise.sh", "./other.sh"), nil, []string{"exercise observe modified"}},
		{"exercise replaced", strings.Replace(twoExercises(true), "id: observe", "id: watch", 1), nil, []string{"exercise observe removed"}},
		{"script", validManifest, entry(0, func(e *TreeEntry) { e.BlobOID = other }), []string{"file exercise.sh modified"}},
		{"script mode", validManifest, entry(0, func(e *TreeEntry) { e.Mode = "100644" }), []string{"file exercise.sh modified"}},
		{"asset removed", validManifest, func(e []TreeEntry) []TreeEntry { return slices.Delete(e, 1, 2) }, []string{"file index.html removed"}},
		{"symlink target", validManifest, entry(2, func(e *TreeEntry) { e.BlobOID = other }), []string{"file latest modified"}},
		{"rename", validManifest, entry(0, func(e *TreeEntry) { e.Path = "run.sh" }), []string{"file exercise.sh removed to run.sh"}},
		{"addition and edit", twoExercises(false), entry(0, func(e *TreeEntry) { e.BlobOID = other }), []string{"file exercise.sh modified"}},
		{"kit removed", replace("id: sample", "id: extra"), nil, []string{"kit sample removed"}},
		{"manifest removed", "", nil, []string{"kit sample removed"}},
		{"manifest unreadable", "kits: [", nil, []string{"manifest head unreadable"}},
		{"duplicate entry", validManifest + copyOfKit, nil, []string{"kit sample modified"}},
		{"addition breaks the kit", validManifest, func(e []TreeEntry) []TreeEntry { return append(e, TreeEntry{"160000", "vendor", other}) }, []string{"kit sample modified"}},
	} {
		base, head := snapshot(t, validManifest, sampleTree(nil)), snapshot(t, c.manifest, sampleTree(c.tree))
		got := compared(t, base, head, KitProtection{Whole: true})
		if !slices.Equal(labels(got), c.want) {
			t.Errorf("%s: %v, want %v", c.name, labels(got), c.want)
		}
		// A repository without an approval of this kit protects nothing.
		if got := compared(t, base, head, KitProtection{}); len(got) != 0 && c.name != "manifest unreadable" {
			t.Errorf("%s without an approval: %v", c.name, labels(got))
		}
	}
	reordered := compared(t, snapshot(t, twoExercises(false), sampleTree(nil)), snapshot(t, twoExercises(true), sampleTree(nil)), KitProtection{Whole: true})
	if want := []string{"exercise_order sample modified"}; !slices.Equal(labels(reordered), want) {
		t.Errorf("reordered exercises: %v", labels(reordered))
	}
	// A kit that only the head declares has nothing to protect, and a base that
	// cannot be parsed might hold any approved kit.
	if got := compared(t, snapshot(t, "", nil), snapshot(t, validManifest, sampleTree(nil)), KitProtection{Whole: true}); len(got) != 0 {
		t.Errorf("first addition: %v", labels(got))
	}
	if got := compared(t, snapshot(t, "kits: [", nil), snapshot(t, validManifest, sampleTree(nil)), KitProtection{Whole: true}); !slices.Equal(labels(got), []string{"manifest base unreadable"}) {
		t.Errorf("unreadable base: %v", labels(got))
	}
}

// After an addition merged, only the content that a person approved stays
// protected, also in the form that an approved change gave it.
func TestKitComparisonKeepsApprovedPartsOfAGrownKit(t *testing.T) {
	approved, _, found, err := snapshot(t, validManifest, sampleTree(nil)).KitAt("sample")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	grown := sampleTree(func(e []TreeEntry) []TreeEntry {
		return append(e, TreeEntry{"100755", "refund.sh", strings.Repeat("f", 40)})
	})
	base := snapshot(t, twoExercises(false), grown)
	protection := KitProtection{Contracts: []KitContract{approved}}
	edit := func(manifest, path string) []string {
		tree := map[string][]TreeEntry{"sample": slices.Clone(grown["sample"])}
		for i := range tree["sample"] {
			if tree["sample"][i].Path == path {
				tree["sample"][i].BlobOID = strings.Repeat("9", 40)
			}
		}
		return labels(compared(t, base, snapshot(t, manifest, tree), protection))
	}
	if got := edit(strings.Replace(twoExercises(false), "timeout_seconds: 60\n        prerequisites: []", "timeout_seconds: 61\n        prerequisites: []", 1), "refund.sh"); len(got) != 0 {
		t.Errorf("an unapproved addition is protected: %v", got)
	}
	if got := edit(strings.Replace(twoExercises(false), "[readable]", "[present]", 1), "exercise.sh"); !slices.Equal(got, []string{"exercise observe modified", "file exercise.sh modified"}) {
		t.Errorf("an approved part lost its protection: %v", got)
	}

	// A person approved another script, which then merged.
	replaced := sampleTree(func(e []TreeEntry) []TreeEntry { e[0].BlobOID = strings.Repeat("7", 40); return e })
	step := compared(t, snapshot(t, validManifest, sampleTree(nil)), snapshot(t, validManifest, replaced), protection)
	next := sampleTree(func(e []TreeEntry) []TreeEntry { e[0].BlobOID = strings.Repeat("8", 40); return e })
	if got := compared(t, snapshot(t, validManifest, replaced), snapshot(t, validManifest, next), protection); len(got) != 0 {
		t.Fatalf("the fixture protects the replacement already: %v", labels(got))
	}
	// The replacement of one file says nothing about a field that is absent.
	bare := strings.Replace(validManifest, "    ui: {argv: [\"./ui.sh\"], port: 8080, assets: [index.html]}\n", "", 1)
	if got := compared(t, snapshot(t, bare, replaced), snapshot(t, validManifest, replaced), KitProtection{Contracts: []KitContract{step[0].Contract()}}); len(got) != 0 {
		t.Errorf("a replaced file protects another item: %v", labels(got))
	}
	protection.Contracts = append(protection.Contracts, step[0].Contract())
	if got := compared(t, snapshot(t, validManifest, replaced), snapshot(t, validManifest, next), protection); !slices.Equal(labels(got), []string{"file exercise.sh modified"}) {
		t.Errorf("an approved replacement is not protected: %v", labels(got))
	}
}

// Git keeps what the base branch holds, apart from what the head changed since
// it branched. The guard judges the content that would merge.
//
// case: req-verification-kits AC-12.1
func TestKitComparisonJudgesTheCurrentBase(t *testing.T) {
	const one, two, three = "100755 1111111111111111111111111111111111111111", "100755 2222222222222222222222222222222222222222", "100755 3333333333333333333333333333333333333333"
	moved := strings.Replace(validManifest, "path: kits/sample", "path: kits/moved", 1)
	named := strings.Replace(validManifest, "name: Sample kit", "name: Better kit", 1)
	longer := strings.Replace(validManifest, "timeout_seconds: 120", "timeout_seconds: 121", 1)
	shorter := strings.Replace(validManifest, "timeout_seconds: 120", "timeout_seconds: 2", 1)
	files := func(old, moved string, more ...string) map[string]string {
		out := map[string]string{"kits/sample/run.sh": old, "kits/moved/run.sh": moved, "README.md": one}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		maps.DeleteFunc(out, func(_, value string) bool { return value == "" })
		return out
	}
	for _, c := range []struct {
		name             string
		fork, base, head KitSnapshot
		want             []string
		unsettled        bool
	}{
		{"moved folder, script edited", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, two)), []string{"file run.sh modified"}, false},
		{"moved folder, script removed", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, "")), []string{"file run.sh removed"}, false},
		{"moved folder, script renamed", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, "", "kits/moved/go.sh", one)), []string{"file run.sh removed to go.sh"}, false},
		{"moved folder, old folder edited", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(two, one)), nil, false},
		{"moved folder, other file edited", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, one, "README.md", two)), nil, false},
		{"moved folder, file added", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, one, "kits/moved/more.sh", two)), nil, false},
		{"moved folder, submodule added", commit(validManifest, files(one, one)), commit(moved, files(one, one)), commit(validManifest, files(one, one, "kits/moved/lib", "160000 "+strings.Repeat("a", 40))), []string{"kit sample modified"}, false},
		{"declared later, script edited", commit("", files(one, one)), commit(validManifest, files(one, one)), commit("", files(two, one)), []string{"file run.sh modified"}, false},
		{"base went on, head did not touch it", commit(validManifest, files(one, one)), commit(named, files(two, one)), commit(validManifest, files(one, one, "README.md", two)), nil, false},
		{"same edit on both sides", commit(validManifest, files(one, one)), commit(longer, files(two, one)), commit(longer, files(two, one)), nil, false},
		{"different edits of one script", commit(validManifest, files(one, one)), commit(validManifest, files(two, one)), commit(validManifest, files(three, one)), nil, true},
		{"different edits of one exercise", commit(validManifest, files(one, one)), commit(longer, files(one, one)), commit(shorter, files(one, one)), nil, true},
		{"edits of different parts", commit(validManifest, files(one, one)), commit(named, files(one, one)), commit(shorter, files(one, one)), []string{"exercise observe modified"}, false},
		{"base dropped the kit", commit(validManifest, files(one, one)), commit("", files(one, one)), commit(validManifest, files(two, one)), nil, false},
		{"head moves the folder", commit(validManifest, files(one, "")), commit(validManifest, files(one, "")), commit(moved, files("", one)), []string{"field path modified"}, false},
	} {
		changes, err := KitComparison{c.fork, c.base, c.head}.Compare(map[string]KitProtection{"sample": {Whole: true}})
		var unsettled *UnsettledKitError
		if errors.As(err, &unsettled) != c.unsettled || err != nil && !c.unsettled {
			t.Errorf("%s: %v", c.name, err)
		}
		if !slices.Equal(labels(changes), c.want) {
			t.Errorf("%s: %v, want %v", c.name, labels(changes), c.want)
		}
		for _, change := range changes {
			if change.Change == KitChangeEdited && change.Kind == KitItemFile && change.After != two {
				t.Errorf("%s records %q as the result", c.name, change.After)
			}
		}
	}
	// A repeated entry in the base does not hide an edit of its script.
	double := validManifest + strings.SplitN(validManifest, "kits:\n", 2)[1]
	base := commit(double, files(one, one))
	changes, err := KitComparison{base, base, commit(double, files(two, one))}.Compare(map[string]KitProtection{"sample": {Whole: true}})
	if err != nil || !slices.Contains(labels(changes), "file run.sh modified") {
		t.Errorf("repeated entry: %v, %v", labels(changes), err)
	}
}
