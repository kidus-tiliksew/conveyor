package store

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// RequirementParentNode is what the parent check needs to know about one
// requirement. ParentID is the parent of its current confirmed version.
type RequirementParentNode struct {
	ParentID  string
	Confirmed bool
	Archived  bool
}

// RequirementParentLookup reads one requirement of the bound workspace inside
// the caller's transaction. An unknown ID is ErrNotFound.
type RequirementParentLookup func(id string) (RequirementParentNode, error)

// ResolveRequirementParent replaces a proposal's parent input with the parent
// that the version stores. A proposal that states no parent keeps current, the
// parent of the confirmed version. A stated empty parent makes a root.
func ResolveRequirementParent(version *core.RequirementVersion, current string) {
	version.ParentID = strings.TrimSpace(version.ParentID)
	if version.ParentID == "" && !version.ParentIDSet {
		version.ParentID = current
	}
	// The stored version holds only the result, so every read of it is equal.
	version.ParentIDSet = false
}

// ValidateRequirementParent checks the link from childID to parentID before a
// store writes it. current is the child's confirmed parent. A link that already
// holds passes, so a text revision still works after its parent is archived.
//
// The walk follows confirmed links only, because a pending version of another
// requirement can still be dismissed. publish is true at confirmation, which
// also needs a confirmed parent: a draft parent can disappear.
//
// The caller holds the workspace's document lock from before the first lookup
// to the commit. Without it, two opposite moves can each pass and close a loop.
func ValidateRequirementParent(childID, parentID, current string, publish bool, lookup RequirementParentLookup) error {
	if parentID == "" || parentID == current {
		return nil
	}
	visited := map[string]bool{childID: true}
	for id := parentID; id != ""; {
		if visited[id] {
			return Refusef("requirement %s cannot have parent %s because the link makes a cycle", childID, parentID)
		}
		visited[id] = true
		node, err := lookup(id)
		if errors.Is(err, ErrNotFound) {
			return Missingf("parent requirement %s not found", id)
		}
		if err != nil {
			return fmt.Errorf("read parent requirement %s: %w", id, err)
		}
		if id == parentID {
			if node.Archived {
				return Refusef("requirement %s cannot have parent %s because that requirement is archived", childID, parentID)
			}
			if publish && !node.Confirmed {
				return Refusef("requirement %s cannot have parent %s until a version of that requirement is confirmed", childID, parentID)
			}
		}
		id = node.ParentID
	}
	return nil
}
