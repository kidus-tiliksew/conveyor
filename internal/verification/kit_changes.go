package verification

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// CompareKits lists every way in which head changes or removes protected
// content of base, in a stable order. A kit that base does not declare has
// nothing to protect. Added kits, exercises and files are not differences.
func CompareKits(base, head KitSnapshot, protected map[string]KitProtection) ([]KitChange, error) {
	changes := []KitChange{}
	if len(protected) == 0 {
		return changes, nil
	}
	if base.ManifestHash != "" && base.Manifest == nil {
		// Nobody can tell which kits this base declares, so every approved kit
		// counts as at risk until a person decides.
		for id := range protected {
			changes = append(changes, KitChange{KitID: id, Kind: KitItemManifest, Name: "base", Change: KitChangeUnreadable, Before: base.ManifestHash, After: head.ManifestHash})
		}
		return sortKitChanges(changes), nil
	}
	before, err := base.copies()
	if err != nil {
		return nil, err
	}
	after, err := head.copies()
	if err != nil {
		return nil, err
	}
	for id, protection := range protected {
		if !protection.protects(before[id]) || len(before[id]) == 0 {
			continue
		}
		if head.ManifestHash != "" && head.Manifest == nil {
			changes = append(changes, KitChange{KitID: id, Kind: KitItemManifest, Name: "head", Change: KitChangeUnreadable, Before: base.ManifestHash, After: head.ManifestHash})
			continue
		}
		changes = append(changes, compareKit(id, before[id], after[id], protection)...)
	}
	return sortKitChanges(changes), nil
}

// Declares reports whether the snapshot names the kit at all.
func (s KitSnapshot) Declares(id string) bool {
	return s.Manifest != nil && slices.ContainsFunc(s.Manifest.Kits, func(kit Kit) bool { return kit.ID == id })
}

// CompareLaterKit covers a kit that the base branch declared after the head
// branched. The head cannot declare it, but it can still change a file that
// the kit now uses, and Git merges that without a conflict. paths lists what
// the head changed.
func CompareLaterKit(tip KitSnapshot, id string, protection KitProtection, paths []string) ([]KitChange, error) {
	copies, err := tip.copies()
	if err != nil {
		return nil, err
	}
	changes := []KitChange{}
	for _, c := range copies[id] {
		for _, path := range paths {
			name, inside := strings.CutPrefix(path, c.kit.Path+"/")
			value := c.contract[KitItem{KitItemFile, name}]
			if inside && value != "" && protection.holds(KitItem{KitItemFile, name}, value) {
				changes = append(changes, KitChange{KitID: id, Kind: KitItemFile, Name: name, Change: KitChangeEdited, Before: value})
			}
		}
	}
	return sortKitChanges(changes), nil
}

func copiesHash(copies []kitCopy) string {
	parts := [][]byte{}
	for _, c := range copies {
		items := []string{}
		for item, value := range c.contract {
			items = append(items, item.Kind+"\x00"+item.Name+"\x00"+value)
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

func compareKit(id string, before, after []kitCopy, protection KitProtection) []KitChange {
	if len(after) == 0 {
		return []KitChange{{KitID: id, Kind: KitItemKit, Name: id, Change: KitChangeRemoved, Before: copiesHash(before)}}
	}
	if len(before) > 1 || len(after) > 1 {
		// With a repeated ID no copy is the kit, so only an identical set of
		// copies counts as unchanged.
		if from, to := copiesHash(before), copiesHash(after); from != to {
			return []KitChange{{KitID: id, Kind: KitItemKit, Name: id, Change: KitChangeEdited, Before: from, After: to}}
		}
		return nil
	}
	from, to := before[0], after[0]
	holds := func(item KitItem) bool {
		return protection.holds(item, from.contract[item])
	}
	items := map[KitItem]bool{}
	for item := range from.contract {
		items[item] = true
	}
	for item := range to.contract {
		// An optional field that the base leaves out was approved as absent.
		if item.Kind == KitItemField {
			items[item] = true
		}
	}
	changes := []KitChange{}
	for item := range items {
		old, now := from.contract[item], to.contract[item]
		if old == now || !holds(item) {
			continue
		}
		change := KitChange{KitID: id, Kind: item.Kind, Name: item.Name, Change: KitChangeEdited, Before: old, After: now}
		if now == "" {
			change.Change = KitChangeRemoved
			if item.Kind == KitItemFile {
				change.RenamedTo = renamedFile(from.contract, to.contract, old)
			}
		}
		changes = append(changes, change)
	}
	// The runner runs exercises in the declared order. New ones can stand
	// between approved ones, but approved ones keep their order.
	order := func(kit Kit) string {
		kept := slices.DeleteFunc(exerciseIDs(kit), func(name string) bool {
			item := KitItem{KitItemExercise, name}
			return from.contract[item] == "" || to.contract[item] == "" || !holds(item)
		})
		encoded, _ := json.Marshal(kept)
		return contentHash(encoded)
	}
	if old, now := order(from.kit), order(to.kit); old != now {
		changes = append(changes, KitChange{KitID: id, Kind: KitItemOrder, Name: id, Change: KitChangeEdited, Before: old, After: now})
	}
	if !from.invalid && to.invalid && len(changes) == 0 {
		// An addition that makes the kit invalid stops its approved checks.
		changes = append(changes, KitChange{KitID: id, Kind: KitItemKit, Name: id, Change: KitChangeEdited, Before: "valid", After: "invalid"})
	}
	return changes
}

// renamedFile finds the first added file that holds the removed file's bytes
// and mode.
func renamedFile(from, to KitContract, value string) string {
	found := ""
	for item, candidate := range to {
		if item.Kind != KitItemFile || candidate != value || from[item] != "" {
			continue
		}
		if found == "" || item.Name < found {
			found = item.Name
		}
	}
	return found
}

func sortKitChanges(changes []KitChange) []KitChange {
	slices.SortFunc(changes, func(a, b KitChange) int {
		return cmp.Or(strings.Compare(a.KitID, b.KitID), strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name))
	})
	return changes
}
