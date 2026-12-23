package core

import (
	"slices"
	"testing"
)

// A design that a submission attaches leaves the designs attached before it in
// their order and goes into its own group after them
// (req-task-centric-delivery REQ-6).
func TestB9GovStableGroups(t *testing.T) {
	t.Parallel()
	// Neither the snapshot order nor the ID order is the attachment order.
	snapshot := GovernanceSnapshot{Decisions: []Decision{}}
	for _, id := range []string{"t", "r", "a", "z", "m"} {
		snapshot.Designs = append(snapshot.Designs, GovernanceDesignContext{ID: id, Title: "Title of " + id, Version: 1})
	}
	type listed struct {
		ID    string
		Group GovernanceDesignGroup
	}
	project := func(provenance GovernanceDesignProvenance) (all []listed, attached []string, references GovernanceReferences) {
		references = ProjectGovernanceReferences(snapshot, "app", provenance, nil)
		for _, design := range references.Designs {
			all = append(all, listed{design.ID, design.Group})
			if design.Group == GovernanceDesignAttached {
				attached = append(attached, design.ID)
			}
		}
		return all, attached, references
	}
	provenance := GovernanceDesignProvenance{Attached: []string{"z", "m", "t"}}
	before, attachedBefore, _ := project(provenance)
	if want := []string{"z", "m", "t"}; !slices.Equal(attachedBefore, want) {
		t.Errorf("before the diff attachment: attached order wants z,m,t, got %q", attachedBefore)
	}
	if want := (listed{"a", GovernanceDesignRepository}); !slices.Contains(before, want) {
		t.Errorf("before the diff attachment: list=%+v, want %+v in it", before, want)
	}

	provenance.DiffScoped = []string{"a"}
	provenance.MatchingPaths = map[string][]string{"a": {"internal/a.go"}}
	after, attachedAfter, references := project(provenance)
	if !slices.Equal(attachedAfter, attachedBefore) || !slices.Equal(attachedAfter, []string{"z", "m", "t"}) {
		t.Errorf("after the diff attachment: attached order wants z,m,t, got %q, before %q", attachedAfter, attachedBefore)
	}
	want := []listed{
		{"z", GovernanceDesignAttached}, {"m", GovernanceDesignAttached}, {"t", GovernanceDesignAttached},
		{"a", GovernanceDesignDiffScoped}, {"r", GovernanceDesignRepository},
	}
	if !slices.Equal(after, want) {
		t.Errorf("a must follow t as diff_scoped: list=%+v, want %+v", after, want)
	}
	for _, design := range references.Designs {
		paths := []string{}
		if design.ID == "a" {
			paths = []string{"internal/a.go"}
		}
		if !slices.Equal(design.MatchingPaths, paths) {
			t.Errorf("%s matching paths=%q, want %q", design.ID, design.MatchingPaths, paths)
		}
	}
}
