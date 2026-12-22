package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestContextDeltaAndEnvelopeBounds(t *testing.T) {
	var descriptors []ContextDescriptor
	for i := 0; i < 150; i++ {
		descriptors = append(descriptors, ContextDescriptor{ArtifactID: fmt.Sprint(i), Node: LineageNode{Type: LineageTask, ID: "task"}, SelectionReason: "task_local_artifact", Origin: "source", EdgePath: []LineageLink{{SrcID: strings.Repeat("p", 2048), DstID: strings.Repeat("q", 2048)}}})
	}
	list := DescribeContext(descriptors, 64)
	if list.Count != 150 || len(list.Items) != 64 || !list.Truncated {
		t.Fatal(list)
	}
	snapshot := ContextSnapshot{Schema: 1, Artifacts: list, Omissions: DescribeContext(descriptors, 64)}
	snapshot.Seal()
	revision := snapshot.Revision
	f := CompareContext(snapshot, &snapshot)
	// Equal revisions over cut lists stay unavailable (component-work-orders).
	requireUnavailableContext(t, f)
	f.Additions = list
	f.Removals = list
	f.Changes = list
	f = BoundContextFreshness(f)
	b, _ := json.Marshal(f)
	if len(b) > ContextEnvelopeBytes || !f.Truncated || f.SelectionRevision != revision || f.Snapshot.Artifacts.Count != 150 || f.Snapshot.Artifacts.Digest != list.Digest {
		t.Fatalf("invalid bound: %d", len(b))
	}
	if f.ComparisonStatus != "unavailable" {
		t.Fatal(f.ComparisonStatus)
	}
	unknown := CompareContext(snapshot, nil)
	if unknown.ComparisonStatus != "unavailable" || unknown.Additions.Count != 0 {
		t.Fatal("invented unknown-baseline additions")
	}
	// Replacing overflow identities cannot be hidden by a stable returned prefix.
	descriptors[149].ArtifactID = "replacement"
	changed := DescribeContext(descriptors, 64)
	if changed.Digest == list.Digest {
		t.Fatal("overflow identity not hashed")
	}
}

// requireUnavailableContext checks the status and that no delta leaks.
func requireUnavailableContext(t *testing.T, f ContextFreshness) {
	t.Helper()
	if f.ComparisonStatus != "unavailable" {
		t.Errorf("comparison status = %q, want unavailable", f.ComparisonStatus)
	}
	for _, delta := range []struct {
		name string
		list ContextDescriptors
	}{{"additions", f.Additions}, {"removals", f.Removals}, {"changes", f.Changes}} {
		if delta.list.Count != 0 || len(delta.list.Items) != 0 {
			t.Errorf("%s = %d counted, %d listed, want none", delta.name, delta.list.Count, len(delta.list.Items))
		}
	}
}

// A cut-short list or a missing baseline compares as unavailable, whatever
// the revisions (component-work-orders).
func TestCompareContextListCompleteness(t *testing.T) {
	descriptor := func(id string, event int64) ContextDescriptor {
		return ContextDescriptor{ArtifactID: id, Node: LineageNode{Type: LineageTask, ID: "task"}, SourceEventID: event, SelectionReason: "task_local_artifact", Origin: "source"}
	}
	seal := func(artifacts, omissions []ContextDescriptor) ContextSnapshot {
		s := ContextSnapshot{Schema: 1, Artifacts: DescribeContext(artifacts, 64), Omissions: DescribeContext(omissions, 64)}
		s.Seal()
		return s
	}
	priorArtifacts := []ContextDescriptor{descriptor("artifact-changed", 1), descriptor("artifact-removed", 1)}
	priorOmissions := []ContextDescriptor{descriptor("omission-changed", 1), descriptor("omission-removed", 1)}
	currentArtifacts := []ContextDescriptor{descriptor("artifact-changed", 2), descriptor("artifact-added", 1)}
	currentOmissions := []ContextDescriptor{descriptor("omission-changed", 2), descriptor("omission-added", 1)}
	prior := seal(priorArtifacts, priorOmissions)
	different := seal(currentArtifacts, currentOmissions)

	// Each cut shortens one list after the seal, so the revisions stay as the
	// row states and only the list's cut mark can decide the result.
	cuts := []struct {
		name  string
		apply func(current, prior *ContextSnapshot)
	}{
		{"prior artifacts", func(_, p *ContextSnapshot) { p.Artifacts = DescribeContext(priorArtifacts, 1) }},
		{"prior omissions", func(_, p *ContextSnapshot) { p.Omissions = DescribeContext(priorOmissions, 1) }},
		{"current artifacts", func(c, _ *ContextSnapshot) { c.Artifacts = DescribeContext(c.Artifacts.Items, 1) }},
		{"current omissions", func(c, _ *ContextSnapshot) { c.Omissions = DescribeContext(c.Omissions.Items, 1) }},
	}
	for _, revisions := range []struct {
		name    string
		current ContextSnapshot
	}{{"equal", prior}, {"different", different}} {
		for _, cut := range cuts {
			t.Run(revisions.name+" revisions, cut "+cut.name, func(t *testing.T) {
				c, p := revisions.current, prior
				cut.apply(&c, &p)
				marks := 0
				for _, list := range []ContextDescriptors{c.Artifacts, c.Omissions, p.Artifacts, p.Omissions} {
					if list.Truncated {
						marks++
					}
				}
				if marks != 1 || (c.Revision == p.Revision) != (revisions.name == "equal") {
					t.Fatalf("bad row: %d cut lists, revisions %s and %s", marks, c.Revision, p.Revision)
				}
				f := CompareContext(c, &p)
				requireUnavailableContext(t, f)
				if !f.Truncated || f.BaselineRevision != p.Revision {
					t.Errorf("truncated = %t, baseline = %q, want true and %q", f.Truncated, f.BaselineRevision, p.Revision)
				}
			})
		}
	}
	t.Run("equal revisions, full lists", func(t *testing.T) {
		f := CompareContext(prior, &prior)
		if f.ComparisonStatus != "unchanged" || f.Truncated || f.Additions.Count != 0 || f.Removals.Count != 0 || f.Changes.Count != 0 {
			t.Fatalf("status = %q, truncated = %t, deltas = %d/%d/%d", f.ComparisonStatus, f.Truncated, f.Additions.Count, f.Removals.Count, f.Changes.Count)
		}
	})
	t.Run("different revisions, full lists", func(t *testing.T) {
		f := CompareContext(different, &prior)
		ids := func(list ContextDescriptors) string {
			var out []string
			for _, d := range list.Items {
				out = append(out, d.ArtifactID)
			}
			return strings.Join(out, ",")
		}
		if f.ComparisonStatus != "changed" || f.Truncated {
			t.Fatalf("status = %q, truncated = %t", f.ComparisonStatus, f.Truncated)
		}
		if a, r, c := ids(f.Additions), ids(f.Removals), ids(f.Changes); a != "artifact-added,omission-added" || r != "artifact-removed,omission-removed" || c != "artifact-changed,omission-changed" {
			t.Fatalf("additions = %s, removals = %s, changes = %s", a, r, c)
		}
	})
	t.Run("full lists, missing baseline", func(t *testing.T) {
		f := CompareContext(different, nil)
		requireUnavailableContext(t, f)
		if f.Truncated || f.BaselineRevision != "" {
			t.Errorf("truncated = %t, baseline = %q, want false and none", f.Truncated, f.BaselineRevision)
		}
	})
}

func TestContextDeltaTracksProvenanceAndOmission(t *testing.T) {
	d := ContextDescriptor{ArtifactID: "a", Node: LineageNode{Type: LineageTask, ID: "task"}, SelectionReason: "task_local_artifact", Origin: "source"}
	old := ContextSnapshot{Schema: 1, Artifacts: DescribeContext([]ContextDescriptor{d}, 64)}
	old.Seal()
	next := old
	d.SourceEventID = 7
	next.Artifacts = DescribeContext([]ContextDescriptor{d}, 64)
	next.Seal()
	f := CompareContext(next, &old)
	if f.Changes.Count != 1 || f.Additions.Count != 0 || f.Removals.Count != 0 {
		t.Fatal(f)
	}
	next.Artifacts = DescribeContext(nil, 64)
	d.OmissionReason = "renderable_bytes"
	next.Omissions = DescribeContext([]ContextDescriptor{d}, 64)
	next.Seal()
	f = CompareContext(next, &old)
	if f.Changes.Count != 1 {
		t.Fatal("omission classification not changed")
	}
}
