package verification

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// Bounds of the committed tree check.
const (
	// maxKitLinkBytes is the longest symlink target that is followed.
	maxKitLinkBytes = 4096
	// maxKitLinkSteps ends a cycle: a path that needs this many links fails.
	maxKitLinkSteps = 40
	// maxKitTreeFaults bounds the causes that one kit lists, so a kit with
	// many bad entries cannot fill the receipt.
	maxKitTreeFaults = 20
)

// IsolatedTree is one committed repository tree, as the forge or local Git
// lists it. Discovery and the local check share it, so both judge the same
// commit the same way and no check depends on what a checkout made of a link.
type IsolatedTree struct {
	entries map[string]TreeEntry
	// folders also holds folders that the reader listed only through a file.
	folders map[string]bool
	paths   []string
	read    func(TreeEntry) ([]byte, error)
	targets map[string][]byte
	failure error
}

// NewIsolatedTree indexes a tree by repository path. The entries include
// folders and gitlinks. read returns the exact blob of a symlink, and its
// error always means that the read failed, never that the link is bad.
func NewIsolatedTree(entries map[string]TreeEntry, read func(TreeEntry) ([]byte, error)) *IsolatedTree {
	t := &IsolatedTree{entries: entries, folders: map[string]bool{".": true}, read: read, targets: map[string][]byte{}}
	for p, e := range entries {
		t.paths = append(t.paths, p)
		if e.Mode == "040000" {
			t.folders[p] = true
		}
		for above := path.Dir(p); !t.folders[above]; above = path.Dir(above) {
			t.folders[above] = true
		}
	}
	sort.Strings(t.paths)
	return t
}

// ReadFailure returns the first failed symlink read. After one, no fault that
// the tree reported can be trusted, because a check may have stopped early.
func (t *IsolatedTree) ReadFailure() error { return t.failure }

// target reads one symlink. The first failed read ends all reading, so a
// refused or rate-limited caller sends no further request.
func (t *IsolatedTree) target(e TreeEntry) (string, error) {
	if t.failure != nil {
		return "", t.failure
	}
	raw, known := t.targets[e.Path]
	if !known {
		var err error
		if raw, err = t.read(e); err != nil {
			t.failure = err
			return "", err
		}
		if len(raw) > maxKitLinkBytes {
			// Many links can name one large blob. The refusal needs only its
			// length, so do not keep the rest in memory for each of them.
			raw = append([]byte(nil), raw[:maxKitLinkBytes+1]...)
		}
		t.targets[e.Path] = raw
	}
	if len(raw) > maxKitLinkBytes {
		return "", fmt.Errorf("symlink target exceeds %d bytes", maxKitLinkBytes)
	}
	if len(raw) == 0 {
		return "", errors.New("symlink has an empty target")
	}
	if path.IsAbs(string(raw)) {
		return "", errors.New("symlink has an absolute target")
	}
	return string(raw), nil
}

// CheckPath is a PathCheck over the committed tree. It walks one component at
// a time, as the operating system does. Joining a target as text instead would
// let a "link/.." step hide an escape. The path may be new below a folder, also
// below a link to a folder, and then the error is fs.ErrNotExist. A link that
// does not lead to a committed entry, and a path below a file, give another
// error.
func (t *IsolatedTree) CheckPath(boundary, relative string) error {
	escape := errors.New("path escapes the kit folder")
	if boundary == "." {
		escape = errors.New("path escapes the repository")
	}
	if path.IsAbs(relative) || !inTreeFolder(boundary, relative) {
		return escape
	}
	// The first fromLinks parts of rest come from link targets, and the parts
	// after them from the path itself.
	at, rest, links, fromLinks := ".", strings.Split(relative, "/"), 0, 0
	for len(rest) > 0 {
		part, fromLink := rest[0], fromLinks > 0
		rest = rest[1:]
		if fromLink {
			fromLinks--
		}
		switch part {
		case "", ".":
			continue
		case "..":
			if at == "." {
				return escape
			}
			at = path.Dir(at)
			if !inTreeFolder(boundary, at) {
				// Coming back later does not help: the way back depends on
				// folders that the digest does not cover.
				return escape
			}
			continue
		}
		next := path.Join(at, part)
		e, listed := t.entries[next]
		switch {
		case listed && e.Mode == "120000":
			// The digest does not cover a link outside the boundary, so
			// its target could change without a new digest.
			if !inTreeFolder(boundary, next) {
				return escape
			}
			if links++; links == maxKitLinkSteps {
				return fmt.Errorf("symlink cycle, or a chain of %d or more links", maxKitLinkSteps)
			}
			target, err := t.target(e)
			if err != nil {
				return err
			}
			parts := strings.Split(target, "/")
			rest = append(parts, rest...)
			fromLinks += len(parts)
		case listed && e.Mode == "160000":
			return errors.New("path leads into a gitlink")
		case t.folders[next]:
			at = next
		case listed && len(rest) == 0:
			at = next
		case !inTreeFolder(boundary, next) && !inTreeFolder(next, boundary):
			return escape
		case listed && fromLink:
			return fmt.Errorf("%q is a file, and the link needs a folder there", next)
		case listed:
			// Nothing can ever lie below a file, so the rest of the path is
			// not new.
			return fmt.Errorf("%q is a file, and the path goes on below it", next)
		case !fromLink:
			// The commit has no such part, and every link before it led to a
			// folder, so the path itself is new. A declared write destination
			// may be new.
			return &fs.PathError{Op: "find in the commit", Path: next, Err: fs.ErrNotExist}
		default:
			return fmt.Errorf("%q is missing from the commit", next)
		}
	}
	if !inTreeFolder(boundary, at) {
		return escape
	}
	return nil
}

// kitFaults names each committed entry that makes one kit folder unsafe.
func (t *IsolatedTree) kitFaults(folder string) []string {
	root := path.Clean(folder)
	for at := root; at != "."; at = path.Dir(at) {
		// Git lists nothing below a link or a gitlink, so the digest of such
		// a kit would cover none of its files.
		switch t.entries[at].Mode {
		case "120000":
			return []string{fmt.Sprintf("%q: symlink in the kit path", at)}
		case "160000":
			return []string{fmt.Sprintf("%q: gitlink in the kit path", at)}
		}
	}
	if !t.folders[root] {
		return []string{fmt.Sprintf("%q: the commit has no such kit folder", root)}
	}
	prefix := root + "/"
	if root == "." {
		prefix = ""
	}
	var faults []string
	omitted := 0
	add := func(p, cause string) {
		if len(faults) == maxKitTreeFaults {
			omitted++
			return
		}
		faults = append(faults, fmt.Sprintf("%q: %s", p, cause))
	}
	for _, p := range t.paths[sort.SearchStrings(t.paths, prefix):] {
		if !strings.HasPrefix(p, prefix) {
			break
		}
		switch t.entries[p].Mode {
		case "160000":
			add(p, "gitlink is not supported in a kit folder")
		case "120000":
			if err := t.CheckPath(root, p); err != nil {
				if t.failure != nil {
					return nil
				}
				add(p, err.Error())
			}
		}
	}
	if omitted > 0 {
		faults = append(faults, fmt.Sprintf("%d further unsafe entries omitted", omitted))
	}
	return faults
}

// CheckIsolatedKitTree checks every declared kit folder against the committed
// tree and records each fault on the kit that owns the folder, so the other
// kits keep their own status. A folder inside another kit is checked for both.
// The first error joins the recorded faults. The second is a failed read: the
// caller must then drop the whole result instead of blaming a kit.
func CheckIsolatedKitTree(m *Manifest, t *IsolatedTree) (error, error) {
	var faults []error
	for i := range m.Kits {
		k := &m.Kits[i]
		if safePath(k.Path) != nil {
			// The parser already refused the path, and following it could
			// read outside the repository.
			continue
		}
		for _, fault := range t.kitFaults(k.Path) {
			d := Diagnostic{fmt.Sprintf("manifest.kits[%d].path", i), fault}
			k.Diagnostics = append(k.Diagnostics, d)
			faults = append(faults, d)
		}
		if t.failure != nil {
			return nil, t.failure
		}
	}
	return errors.Join(faults...), nil
}

// inTreeFolder reports whether p is the folder or lies below it.
func inTreeFolder(folder, p string) bool {
	if p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	return folder == "." || p == folder || strings.HasPrefix(p, folder+"/")
}

// OnlyInvalidEntries reports whether the receipt holds an invalid kit and each
// invalid kit names only faults of its own entry. A kit that is invalid
// through its manifest or context, or without a reason, gives no proof that
// the other kits are sound.
func (r SelectionReceipt) OnlyInvalidEntries() bool {
	found := false
	for _, k := range r.Kits {
		if k.Eligibility != "invalid" {
			continue
		}
		if len(k.Reasons) == 0 {
			return false
		}
		for _, reason := range k.Reasons {
			if reason.Code != "invalid_entry" {
				return false
			}
		}
		found = true
	}
	return found
}
