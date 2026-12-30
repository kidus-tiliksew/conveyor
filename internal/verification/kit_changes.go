package verification

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// The kinds of a kit item. A kit is compared item by item, because its digest
// also moves when a change only adds an exercise or a file.
const (
	KitItemManifest  = "manifest"
	KitItemKit       = "kit"
	KitItemField     = "field"
	KitItemExercise  = "exercise"
	KitItemOrder     = "exercise_order"
	KitItemFile      = "file"
	KitChangeEdited  = "modified"
	KitChangeRemoved = "removed"
	// KitChangeUnreadable marks a declaration that nobody can compare, so it
	// can hide any change.
	KitChangeUnreadable = "unreadable"
)

// KitSnapshot is what one commit declares. No manifest at all is a proven
// absence. A manifest that does not parse has a hash and no Manifest.
type KitSnapshot struct {
	Revision     string
	ManifestHash string
	Manifest     *Manifest
	Trees        map[string][]TreeEntry
	// Files maps every path of the commit to its Git mode and blob ID. It also
	// holds the files that no kit of this commit declares.
	Files map[string]string
}

// KitComparison names the three commits that decide a merge. Git keeps what
// Base holds, apart from what Head changed since Fork.
type KitComparison struct{ Fork, Base, Head KitSnapshot }

// UnsettledKitError reports a protected part that the base branch and the head
// both changed. Git can combine the two, so nobody can tell from these commits
// what would merge.
type UnsettledKitError struct {
	KitID string
	Item  KitItem
}

func (e *UnsettledKitError) Error() string {
	return "the base branch and the pull request both changed " + e.Item.Kind + " " + e.Item.Name + " of kit " + e.KitID
}

// KitItem names one part of a kit.
type KitItem struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// KitContract holds the approved value of each item of one kit.
type KitContract map[KitItem]string

// KitProtection says what a person approved of one kit in the base. Whole
// protects everything the base holds.
type KitProtection struct {
	Whole     bool
	Contracts []KitContract
}

// KitChange is one difference in protected content. Before and After are
// digests, or a Git mode with a blob ID, and never the content itself.
type KitChange struct {
	KitID  string `json:"kit_id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Change string `json:"change"`
	Before string `json:"before,omitempty"`
	After  string `json:"after,omitempty"`
	// RenamedTo names an added file with the removed file's exact content.
	RenamedTo string `json:"renamed_to,omitempty"`
}

// Contract is what the change leaves in place of a protected item once it
// merges, so the replacement stays protected.
func (c KitChange) Contract() KitContract {
	switch {
	case c.RenamedTo != "":
		return KitContract{{KitItemFile, c.RenamedTo}: c.Before}
	case c.Change == KitChangeEdited && (c.Kind == KitItemField || c.Kind == KitItemExercise || c.Kind == KitItemFile):
		return KitContract{{c.Kind, c.Name}: c.After}
	}
	return nil
}

// Covers reports whether the contract approved what a change replaces. A
// change to the kit as a whole touches every contract of the kit.
func (c KitContract) Covers(change KitChange) bool {
	switch change.Kind {
	case KitItemField, KitItemExercise, KitItemFile:
		return c.approves(KitItem{change.Kind, change.Name}, change.Before)
	}
	return true
}

// approves reports whether the contract names exactly this value. A whole kit
// also approves what it leaves out. The contract of one replacement says
// nothing about any other item.
func (c KitContract) approves(item KitItem, value string) bool {
	approved, named := c[item]
	return approved == value && (named || len(c) > 1)
}

func (p KitProtection) holds(item KitItem, value string) bool {
	return p.Whole || slices.ContainsFunc(p.Contracts, func(c KitContract) bool { return c.approves(item, value) })
}

// protects reports whether a copy of the kit holds an exercise or a file that
// a person approved. Without one, only names agree and no check is at risk.
func (p KitProtection) protects(copies []kitCopy) bool {
	if p.Whole {
		return true
	}
	for _, c := range copies {
		for item, value := range c.contract {
			if item.Kind != KitItemField && p.holds(item, value) {
				return true
			}
		}
	}
	return false
}

func contentHash(parts ...[]byte) string {
	h := sha256.New()
	for _, part := range parts {
		sum := sha256.Sum256(part)
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NewKitContract splits a kit into its items. It reads the digest encoding, so
// comments and YAML layout change nothing and a later manifest field is
// covered without a change here.
func NewKitContract(kit Kit, entries []TreeEntry) (KitContract, error) {
	normalized, err := NormalizeKit(kit)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(normalized, &fields); err != nil {
		return nil, err
	}
	var exercises []json.RawMessage
	if err := json.Unmarshal(fields["exercises"], &exercises); err != nil {
		return nil, err
	}
	out := KitContract{}
	for name, value := range fields {
		if name != "id" && name != "exercises" {
			out[KitItem{KitItemField, name}] = contentHash(value)
		}
	}
	for i, exercise := range exercises {
		item := KitItem{KitItemExercise, kit.Exercises[i].ID}
		// A repeated ID makes the kit invalid. Its value covers every copy.
		out[item] = contentHash([]byte(out[item]), exercise)
	}
	for _, entry := range entries {
		out[KitItem{KitItemFile, entry.Path}] = entry.Mode + " " + entry.BlobOID
	}
	return out, nil
}

// kitCopy is one declared kit with what the selection rules say about it.
type kitCopy struct {
	kit      Kit
	contract KitContract
	digest   string
	invalid  bool
}

func (s KitSnapshot) copies() (map[string][]kitCopy, error) {
	out := map[string][]kitCopy{}
	if s.Manifest == nil {
		return out, nil
	}
	receipt := Evaluate(s.Manifest, SelectionContext{Stage: "verify", ManifestRevision: s.Revision, SourceRevision: s.Revision}, s.Trees)
	for i, kit := range s.Manifest.Kits {
		contract, err := NewKitContract(kit, s.Trees[kit.ID])
		if err != nil {
			return nil, err
		}
		out[kit.ID] = append(out[kit.ID], kitCopy{kit, contract, receipt.Kits[i].Digest, receipt.Kits[i].Eligibility == "invalid"})
	}
	return out, nil
}

// KitAt returns one kit that the snapshot declares exactly once, with its
// digest.
func (s KitSnapshot) KitAt(id string) (contract KitContract, digest string, found bool, err error) {
	copies, err := s.copies()
	if err != nil || len(copies[id]) != 1 {
		return nil, "", false, err
	}
	return copies[id][0].contract, copies[id][0].digest, true, nil
}

// Compare lists every way in which the merge would change or remove protected
// content of the base, in a stable order. A kit that the base does not declare
// has nothing to protect. Added kits, exercises and files are not differences.
func (c KitComparison) Compare(protected map[string]KitProtection) ([]KitChange, error) {
	changes := []KitChange{}
	if len(protected) == 0 {
		return changes, nil
	}
	unreadable := func(id, name string) KitChange {
		return KitChange{KitID: id, Kind: KitItemManifest, Name: name, Change: KitChangeUnreadable, Before: c.Base.ManifestHash, After: c.Head.ManifestHash}
	}
	if c.Base.ManifestHash != "" && c.Base.Manifest == nil {
		// Nobody can tell which kits this base declares, so every approved kit
		// counts as at risk until a person decides.
		for id := range protected {
			changes = append(changes, unreadable(id, "base"))
		}
		return sortKitChanges(changes), nil
	}
	fork, err := c.Fork.copies()
	if err != nil {
		return nil, err
	}
	base, err := c.Base.copies()
	if err != nil {
		return nil, err
	}
	head, err := c.Head.copies()
	if err != nil {
		return nil, err
	}
	// A head that keeps the manifest of the fork declares nothing itself.
	untouched := c.Fork.ManifestHash == c.Head.ManifestHash
	for _, id := range slices.Sorted(maps.Keys(protected)) {
		protection := protected[id]
		if len(base[id]) == 0 || !protection.protects(base[id]) {
			continue
		}
		if !untouched && (c.Head.ManifestHash != "" && c.Head.Manifest == nil || c.Fork.ManifestHash != "" && c.Fork.Manifest == nil) {
			changes = append(changes, unreadable(id, "head"))
			continue
		}
		kit := kitMerge{id: id, protection: protection, fork: fork[id], base: base[id], head: head[id], forkFiles: c.Fork.Files, headFiles: c.Head.Files}
		if len(head[id]) == 1 && head[id][0].kit.Path == base[id][0].kit.Path {
			kit.checked = true
			kit.broken = len(fork[id]) == 1 && !fork[id][0].invalid && head[id][0].invalid
		}
		if untouched {
			// Whatever both commits declare, the merge keeps the base's entry.
			kit.fork, kit.head = base[id], base[id]
		}
		found, err := kit.compare()
		if err != nil {
			return nil, err
		}
		changes = append(changes, found...)
	}
	return sortKitChanges(changes), nil
}

// kitMerge is one kit of the base with what the other two commits hold of it.
type kitMerge struct {
	id                   string
	protection           KitProtection
	fork, base, head     []kitCopy
	forkFiles, headFiles map[string]string
	// checked says that the head declares the kit in this folder itself, and
	// broken that the head made it invalid there.
	checked, broken bool
}

// settle decides one part. changed is true when the merge replaces the base's
// value with the head's.
func (k kitMerge) settle(item KitItem, fork, base, head string) (changed bool, err error) {
	switch {
	case head == fork || head == base:
		return false, nil
	case fork != base:
		return false, &UnsettledKitError{k.id, item}
	}
	return true, nil
}

func (k kitMerge) whole(change, before, after string) []KitChange {
	return []KitChange{{KitID: k.id, Kind: KitItemKit, Name: k.id, Change: change, Before: before, After: after}}
}

func (k kitMerge) compare() ([]KitChange, error) {
	if len(k.fork) > 0 && len(k.head) == 0 {
		return k.whole(KitChangeRemoved, declarationsHash(k.base), ""), nil
	}
	if len(k.fork) > 1 || len(k.base) > 1 || len(k.head) > 1 {
		// With a repeated ID no copy is the kit, so only an identical set of
		// entries counts as unchanged. Their files are compared below.
		from, to := declarationsHash(k.base), declarationsHash(k.head)
		changed, err := k.settle(KitItem{KitItemKit, k.id}, declarationsHash(k.fork), from, to)
		if err != nil {
			return nil, err
		}
		if changed {
			return k.whole(KitChangeEdited, from, to), nil
		}
		changes := []KitChange{}
		for _, base := range k.base {
			one := k
			one.base, one.fork, one.head = []kitCopy{base}, []kitCopy{base}, []kitCopy{base}
			found, err := one.compare()
			if err != nil {
				return nil, err
			}
			changes = append(changes, found...)
		}
		return changes, nil
	}
	base := k.base[0]
	var fork, head kitCopy
	if len(k.fork) == 1 {
		fork = k.fork[0]
	}
	if len(k.head) == 1 {
		head = k.head[0]
	}
	changes := []KitChange{}
	add := func(item KitItem, before, after, renamedTo string) {
		change := KitChange{KitID: k.id, Kind: item.Kind, Name: item.Name, Change: KitChangeEdited, Before: before, After: after, RenamedTo: renamedTo}
		if after == "" {
			change.Change = KitChangeRemoved
		}
		changes = append(changes, change)
	}

	// The manifest entry. An optional field that the base leaves out was
	// approved as absent.
	items := map[KitItem]bool{}
	for item := range base.contract {
		items[item] = true
	}
	for item := range head.contract {
		if item.Kind == KitItemField {
			items[item] = true
		}
	}
	for item := range items {
		if item.Kind == KitItemFile || len(k.head) == 0 || !k.protection.holds(item, base.contract[item]) {
			continue
		}
		changed, err := k.settle(item, fork.contract[item], base.contract[item], head.contract[item])
		if err != nil {
			return nil, err
		}
		if changed {
			add(item, base.contract[item], head.contract[item], "")
		}
	}

	// The files under the folder that the base's kit uses now. The other two
	// commits can hold them for another kit, or for none. Only a head that
	// moves the folder itself is read at its own folder.
	forkFolder, headFolder := base.kit.Path+"/", base.kit.Path+"/"
	if len(k.head) == 1 && fork.kit.Path == base.kit.Path && head.kit.Path != fork.kit.Path {
		headFolder = head.kit.Path + "/"
	}
	for item, before := range base.contract {
		if item.Kind != KitItemFile || !k.protection.holds(item, before) {
			continue
		}
		after := k.headFiles[headFolder+item.Name]
		changed, err := k.settle(item, k.forkFiles[forkFolder+item.Name], before, after)
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		renamedTo := ""
		if after == "" {
			renamedTo = k.renamed(forkFolder, headFolder, before)
		}
		add(item, before, after, renamedTo)
	}

	// The runner runs exercises in the declared order. New ones can stand
	// between approved ones, but approved ones keep their order.
	if len(k.head) == 1 {
		order := func(kit Kit) string {
			kept := slices.DeleteFunc(exerciseIDs(kit), func(name string) bool {
				item := KitItem{KitItemExercise, name}
				value := base.contract[item]
				return value == "" || fork.contract[item] == "" || head.contract[item] == "" || !k.protection.holds(item, value)
			})
			encoded, _ := json.Marshal(kept)
			return contentHash(encoded)
		}
		item := KitItem{KitItemOrder, k.id}
		changed, err := k.settle(item, order(fork.kit), order(base.kit), order(head.kit))
		if err != nil {
			return nil, err
		}
		if changed {
			add(item, order(base.kit), order(head.kit), "")
		}
	}
	if len(changes) == 0 && !base.invalid && k.breaksKit(forkFolder) {
		// An addition that makes the kit invalid stops its approved checks.
		return k.whole(KitChangeEdited, "valid", "invalid"), nil
	}
	return changes, nil
}

// breaksKit reports an addition that can make the kit invalid: one that did so
// in the head's own declaration, or a link or submodule in the kit's folder,
// which a head that does not declare the kit never had checked.
func (k kitMerge) breaksKit(folder string) bool {
	if k.checked {
		return k.broken
	}
	for path, value := range k.headFiles {
		link := strings.HasPrefix(value, "120000 ") || strings.HasPrefix(value, "160000 ")
		if name, inside := strings.CutPrefix(path, folder); inside && link && k.forkFiles[path] == "" && k.base[0].contract[KitItem{KitItemFile, name}] != value {
			return true
		}
	}
	return false
}

// renamed finds the first added file of the kit that holds the removed file's
// bytes and mode.
func (k kitMerge) renamed(forkFolder, headFolder, value string) string {
	found := ""
	for path, candidate := range k.headFiles {
		name, inside := strings.CutPrefix(path, headFolder)
		if inside && candidate == value && k.forkFiles[forkFolder+name] == "" && (found == "" || name < found) {
			found = name
		}
	}
	return found
}

// declarationsHash covers the manifest entries of a kit ID, without files.
func declarationsHash(copies []kitCopy) string {
	parts := [][]byte{}
	for _, c := range copies {
		items := []string{}
		for item, value := range c.contract {
			if item.Kind != KitItemFile {
				items = append(items, item.Kind+"\x00"+item.Name+"\x00"+value)
			}
		}
		slices.Sort(items)
		encoded, _ := json.Marshal(items)
		order, _ := json.Marshal(exerciseIDs(c.kit))
		parts = append(parts, encoded, order)
	}
	return contentHash(parts...)
}

func exerciseIDs(kit Kit) []string {
	ids := []string{}
	for _, exercise := range kit.Exercises {
		ids = append(ids, exercise.ID)
	}
	return ids
}

func sortKitChanges(changes []KitChange) []KitChange {
	slices.SortFunc(changes, func(a, b KitChange) int {
		return cmp.Or(strings.Compare(a.KitID, b.KitID), strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
	})
	return changes
}
