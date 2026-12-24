package core

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDecisionSummaryBoundsAndNormalizes(t *testing.T) {
	t.Parallel()
	for name, statement := range map[string]string{
		"ascii":      strings.Repeat("a", 1000),
		"spaced":     strings.Repeat("word ", 400),
		"multiline":  strings.Repeat("line one\n\n\tline two ", 100),
		"two bytes":  strings.Repeat("é", 500),
		"three":      strings.Repeat("決", 500),
		"four bytes": strings.Repeat("😀", 500),
		"mixed":      "a" + strings.Repeat("決😀", 300),
		"invalid":    strings.Repeat("a\xff", 400),
	} {
		summary := DecisionSummary(statement)
		if !utf8.ValidString(summary) || utf8.RuneCountInString(summary) > DecisionSummaryMaxRunes || len(summary) > DecisionSummaryMaxBytes {
			t.Fatalf("%s: %d runes, %d bytes, valid=%t", name, utf8.RuneCountInString(summary), len(summary), utf8.ValidString(summary))
		}
		if !strings.HasSuffix(summary, "…") {
			t.Fatalf("%s: %q has no visible ellipsis", name, summary)
		}
		if strings.ContainsAny(summary, "\n\t") {
			t.Fatalf("%s: %q is not one line", name, summary)
		}
		if summary != DecisionSummary(statement) {
			t.Fatalf("%s: summary is not deterministic", name)
		}
	}
	if got := DecisionSummary("  Keep\n\n this   whole.\t"); got != "Keep this whole." {
		t.Fatalf("short statement=%q", got)
	}
	exact := strings.Repeat("x", DecisionSummaryMaxBytes)
	if got := DecisionSummary(exact); got != exact {
		t.Fatalf("a statement exactly at the bound was cut: %q", got)
	}
	if got := DecisionSummary(exact + "x"); len(got) != DecisionSummaryMaxBytes || !strings.HasSuffix(got, "…") {
		t.Fatalf("one byte over the bound: %d bytes %q", len(got), got)
	}
}

func deliveryFixtureSnapshot() GovernanceSnapshot {
	design := func(id, path string, version int) GovernanceDesignContext {
		return GovernanceDesignContext{ID: id, Title: "T " + id, Category: "c", Version: version, Content: "BODY " + id, Governs: []GovernedScope{{Repository: "app", Paths: []string{path}}}}
	}
	return GovernanceSnapshot{
		Designs: []GovernanceDesignContext{design("a-repo", "other/**", 4), design("b-diff", "internal/**", 5), design("c-attached", "internal/**", 6), design("d-attached", "other/**", 7), design("e-submitted", "other/**", 8)},
		Decisions: []Decision{
			{ID: "DEC-2", Status: DecisionSuperseded, SupersededBy: "DEC-1", Statement: "RETIRED", Context: "CTX"},
			{ID: "DEC-1", Status: DecisionConfirmed, Statement: "Current\nrule.", Context: "CTX", AlternativesRejected: "ALT"},
		},
		PendingDesignProposals: []PendingSystemDesignProposal{{DocumentID: "z", Version: 2, ProposalEventID: 2}, {DocumentID: "a", Version: 1, ProposalEventID: 1}},
		ResolutionNotes:        []string{"note"},
	}
}

func TestProjectGovernanceReferencesOrdersAndCarriesNoBody(t *testing.T) {
	t.Parallel()
	snapshot := deliveryFixtureSnapshot()
	before := jsonForCompare(t, snapshot)
	references := ProjectGovernanceReferences(snapshot, "app", GovernanceDesignProvenance{Attached: []string{"d-attached", "c-attached", "unpinned-attachment"}, DiffScoped: []string{"e-submitted"}}, []string{"internal/x.go"})
	if after := jsonForCompare(t, snapshot); after != before {
		t.Fatalf("projection changed the snapshot:\n%s\n%s", before, after)
	}
	got := []string{}
	for _, design := range references.Designs {
		got = append(got, design.ID+":"+string(design.Group))
	}
	// Attachment wins an overlap: c-attached's scope also covers the diff.
	want := []string{"d-attached:attached", "c-attached:attached", "b-diff:diff_scoped", "e-submitted:diff_scoped", "a-repo:repository"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order=%v want %v", got, want)
	}
	if references.Designs[0].Version != 7 {
		t.Fatalf("version=%d, want the snapshot's", references.Designs[0].Version)
	}
	encoded := jsonForCompare(t, references)
	for _, forbidden := range []string{"BODY", "CTX", "ALT", "RETIRED", "other/**"} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("references carry %q: %s", forbidden, encoded)
		}
	}
	if references.Decisions[0].ID != "DEC-1" || references.Decisions[0].Summary != "Current rule." || references.Decisions[1].Summary != "" || references.Decisions[1].SupersededBy != "DEC-1" {
		t.Fatalf("decisions=%+v", references.Decisions)
	}
	// An older pin's retired proposal evidence and resolution notes never reach
	// a reference list, and the pin itself is left as recorded (DEC-102(6)).
	for _, forbidden := range []string{"pending_design_proposals", "resolution_notes", "proposal_event_id", "note"} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("references carry retired evidence %q: %s", forbidden, encoded)
		}
	}
	if len(snapshot.PendingDesignProposals) != 2 || len(snapshot.ResolutionNotes) != 1 {
		t.Fatalf("projection changed the recorded pin: %+v", snapshot)
	}
	presented := snapshot.WithoutRetiredEvidence()
	if presented.PendingDesignProposals == nil || len(presented.PendingDesignProposals) != 0 || presented.ResolutionNotes != nil || len(presented.Designs) != len(snapshot.Designs) || len(presented.Decisions) != len(snapshot.Decisions) {
		t.Fatalf("presented snapshot=%+v", presented)
	}
	if len(snapshot.PendingDesignProposals) != 2 || len(snapshot.ResolutionNotes) != 1 {
		t.Fatalf("WithoutRetiredEvidence changed the recorded pin: %+v", snapshot)
	}
	// No diff and no provenance: the diff group is absent and repository order is by ID.
	plain := ProjectGovernanceReferences(snapshot, "app", GovernanceDesignProvenance{}, nil)
	for index, design := range plain.Designs {
		if design.Group != GovernanceDesignRepository {
			t.Fatalf("no-diff design %d group=%s", index, design.Group)
		}
		if index > 0 && plain.Designs[index-1].ID > design.ID {
			t.Fatalf("repository group is not sorted: %+v", plain.Designs)
		}
	}
}

func TestProjectGovernanceReferencesSkipsStayOutOfDiffAndDropUncovered(t *testing.T) {
	t.Parallel()
	snapshot := deliveryFixtureSnapshot()
	provenance := GovernanceDesignProvenance{
		DiffScoped:    []string{"e-submitted"},
		MatchingPaths: map[string][]string{"e-submitted": {"other/x.go"}},
		Skipped: []GovernanceSkippedDesign{{
			ID: "b-diff", Version: 5, MatchingPaths: []string{"internal/x.go"}, Reason: "invariants do not apply", WorkOrderID: "implement-1",
		}},
	}
	references := ProjectGovernanceReferences(snapshot, "app", provenance, []string{"internal/x.go"})
	got := []string{}
	for _, design := range references.Designs {
		got = append(got, design.ID+":"+string(design.Group))
		if design.ID == "b-diff" && design.Group != GovernanceDesignRepository {
			t.Fatalf("skipped design promoted: %+v", design)
		}
		if design.ID == "e-submitted" && (design.Source != SubmissionGovernanceSource || strings.Join(design.MatchingPaths, ",") != "other/x.go") {
			t.Fatalf("diff-derived reference=%+v", design)
		}
		if design.ID == "b-diff" && (design.Source != "" || len(design.MatchingPaths) != 0) {
			t.Fatalf("skipped design carries diff fields: %+v", design)
		}
	}
	want := []string{"c-attached:diff_scoped", "e-submitted:diff_scoped", "a-repo:repository", "b-diff:repository", "d-attached:repository"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order=%v want %v", got, want)
	}
	if len(references.SkippedDesigns) != 1 || references.SkippedDesigns[0].ID != "b-diff" || references.SkippedDesigns[0].WorkOrderID != "implement-1" || references.SkippedDesigns[0].Reason != "invariants do not apply" {
		t.Fatalf("skipped=%+v", references.SkippedDesigns)
	}
	encoded := jsonForCompare(t, references)
	for _, forbidden := range []string{"BODY", "CTX", "ALT", "RETIRED"} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("references carry %q: %s", forbidden, encoded)
		}
	}
	dropped := ProjectGovernanceReferences(snapshot, "app", provenance, []string{"unrelated/x.go"})
	if len(dropped.SkippedDesigns) != 0 {
		t.Fatalf("uncovered skip kept: %+v", dropped.SkippedDesigns)
	}
	kept := ProjectGovernanceReferences(snapshot, "app", provenance, nil)
	if len(kept.SkippedDesigns) != 1 || kept.SkippedDesigns[0].ID != "b-diff" {
		t.Fatalf("nil changedPaths dropped skip: %+v", kept.SkippedDesigns)
	}
}

func TestGovernanceEventReferencesHoldIdentityOnly(t *testing.T) {
	t.Parallel()
	encoded := jsonForCompare(t, GovernanceEventReferences(deliveryFixtureSnapshot()))
	for _, forbidden := range []string{"BODY", "CTX", "ALT", "RETIRED", "Current", "summary"} {
		if strings.Contains(encoded, forbidden) {
			t.Fatalf("event references carry %q: %s", forbidden, encoded)
		}
	}
	for _, required := range []string{`"id":"a-repo"`, `"version":4`, `"id":"DEC-1","status":"confirmed"`, `"superseded_by":"DEC-1"`} {
		if !strings.Contains(encoded, required) {
			t.Fatalf("event references lack %s: %s", required, encoded)
		}
	}
}

func TestOutboundProjectionsLeaveTheSourceIntact(t *testing.T) {
	t.Parallel()
	snapshot := deliveryFixtureSnapshot()
	order := WorkOrder{ID: "o", GovernanceSnapshot: &snapshot, GovernanceSnapshotDigest: "digest", ServedRequirementSnapshot: []ServedRequirementContext{{ID: "r"}}}
	outbound := OutboundWorkOrder(order)
	if outbound.GovernanceSnapshot != nil || outbound.ServedRequirementSnapshot != nil || outbound.GovernanceSnapshotDigest != "digest" {
		t.Fatalf("outbound=%+v", outbound)
	}
	if order.GovernanceSnapshot == nil || order.ServedRequirementSnapshot == nil {
		t.Fatal("projection cleared the source order")
	}
	freshness := ContextFreshness{PriorAuthorityReferences: []string{"system_design:a:v1", "system_design:b:v1"}, Snapshot: ContextSnapshot{AuthorityReferences: []string{"system_design:a:v2", "system_design:b:v1"}, AuthorityDigest: "digest"}}
	projected := OutboundContextFreshness(freshness)
	if projected.Snapshot.AuthorityReferences != nil || projected.Snapshot.AuthorityDigest != "digest" || !reflect.DeepEqual(projected.PriorAuthorityReferences, []string{"system_design:a:v1"}) {
		t.Fatalf("projected=%+v", projected)
	}
	if len(freshness.Snapshot.AuthorityReferences) != 2 || len(freshness.PriorAuthorityReferences) != 2 {
		t.Fatalf("projection changed the source: %+v", freshness)
	}
}

func TestDiffChangedPathsReadsHeadersOnly(t *testing.T) {
	t.Parallel()
	diff := "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1,2 +1,2 @@\n--- a/not/a/header.go\n+++ b/not/a/header.go\n" +
		"diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n" +
		"diff --git a/added.go b/added.go\nnew file mode 100644\n--- /dev/null\n+++ b/added.go\n" +
		"diff --git a/mode only.sh b/mode only.sh\nold mode 100644\nnew mode 100755\n" +
		"diff --git \"a/caf\\303\\251.go\" \"b/caf\\303\\251.go\"\n--- \"a/caf\\303\\251.go\"\n+++ \"b/caf\\303\\251.go\"\n" +
		"diff --git \"a/tab\\there.go\" \"b/tab\\there.go\"\nold mode 100644\nnew mode 100755\n" +
		"diff --git \"a/from\\\"q.go\" \"b/to\\\\q.go\"\nrename from \"from\\\"q.go\"\nrename to \"to\\\\q.go\"\n"
	got := DiffChangedPaths(diff)
	want := []string{"added.go", "café.go", "from\"q.go", "internal/a.go", "mode only.sh", "new.go", "old.go", "tab\there.go", "to\\q.go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("paths=%v want %v", got, want)
	}
	if len(DiffChangedPaths("")) != 0 {
		t.Fatal("empty diff has paths")
	}
}

func TestAppendJSONObjectField(t *testing.T) {
	t.Parallel()
	for input, want := range map[string]string{`{}`: `{"k":1}`, `{"a":2}`: `{"a":2,"k":1}`, "{\"a\":2}\n": `{"a":2,"k":1}`, `[]`: `[]`} {
		if got := string(AppendJSONObjectField([]byte(input), `"k":1`)); got != want {
			t.Fatalf("append to %q=%q want %q", input, got, want)
		}
	}
}

func jsonForCompare(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// TestSelectClaimDecisionIDs covers each text that can cite a decision and
// each text that cannot. Every row also holds one decision that only the texts
// that do not count name.
func TestSelectClaimDecisionIDs(t *testing.T) {
	t.Parallel()
	decisions := []Decision{
		{ID: "DEC-9", Status: DecisionConfirmed, Statement: "Uncited. It names DEC-1."},
		{ID: "DEC-3", Status: DecisionSuperseded, SupersededBy: "DEC-1", Statement: "Old rule."},
		{ID: "DEC-10", Status: DecisionConfirmed, Statement: "Tenth."},
		{ID: "DEC-1", Status: DecisionConfirmed, Statement: "First."},
		{ID: "DEC-2", Status: DecisionConfirmed, Statement: "Second."},
		{ID: "DEC-12", Status: DecisionStatus("proposed"), Statement: "Not authority."},
	}
	governs := func(path string) []GovernedScope {
		return []GovernedScope{{Repository: "conveyor", Paths: []string{path}}}
	}
	designs := func(attached, diff, repository string) []GovernanceDesignContext {
		return []GovernanceDesignContext{
			{ID: "design-attached", Title: "Names DEC-9", Version: 2, Content: attached, Governs: governs("other/**")},
			{ID: "design-diff", Title: "Diff", Version: 4, Content: diff, Governs: governs("internal/pack/**")},
			{ID: "design-repository", Title: "Repository", Version: 1, Content: repository + " DEC-9", Governs: governs("web/**")},
		}
	}
	attached := GovernanceDesignProvenance{Attached: []string{"design-attached"}}
	skipped := GovernanceDesignProvenance{Attached: []string{"design-attached"}, Skipped: []GovernanceSkippedDesign{{ID: "design-diff", Version: 4, Reason: "DEC-9"}}}
	paths := []string{"internal/pack/pack.go"}
	for _, tc := range []struct {
		name       string
		body, plan string
		designs    []GovernanceDesignContext
		provenance GovernanceDesignProvenance
		paths      []string
		want       []string
	}{
		{"task body", "Follow DEC-1.", "", designs("", "", ""), attached, nil, []string{"DEC-1"}},
		{"plan only", "", "DEC-2 applies.", designs("", "", ""), attached, nil, []string{"DEC-2"}},
		{"attached design", "", "", designs("See DEC-1", "", ""), attached, nil, []string{"DEC-1"}},
		{"design found from the diff", "", "", designs("", "See (DEC-2).", ""), attached, paths, []string{"DEC-2"}},
		{"design that only governs the repository", "", "", designs("", "", "See DEC-2"), attached, paths, []string{}},
		{"superseded", "DEC-3", "", designs("", "", ""), attached, nil, []string{"DEC-3"}},
		{"no citation", "Nothing here.", "Nothing here.", designs("", "", ""), attached, paths, []string{}},
		{"skipped design", "", "", designs("", "See DEC-2", ""), skipped, paths, []string{}},
		{"range names its two ends", "DEC-1 to DEC-10", "", designs("", "", ""), attached, nil, []string{"DEC-1", "DEC-10"}},
		{"IDs outside the authority", "DEC-1, DEC-12, DEC-100, DEC-90, DEC-9a and XDEC-9", "", designs("", "", ""), attached, nil, []string{"DEC-1"}},
		{"mixed list", "DEC-3, DEC-2, DEC-2", "DEC-10 and DEC-1", designs("DEC-1", "DEC-3", ""), attached, paths, []string{"DEC-1", "DEC-10", "DEC-2", "DEC-3"}},
	} {
		snapshot := GovernanceSnapshot{Designs: tc.designs, Decisions: decisions}
		references := ProjectGovernanceReferences(snapshot, "conveyor", tc.provenance, tc.paths)
		if len(references.Decisions) != len(decisions) {
			t.Fatalf("%s: the full list holds %d decisions, want the uncited ones too", tc.name, len(references.Decisions))
		}
		got := SelectClaimDecisionIDs(snapshot, references.Designs, tc.body, tc.plan)
		if got == nil || !slices.Equal(got, tc.want) {
			t.Fatalf("%s: selected %#v, want %#v", tc.name, got, tc.want)
		}
	}
	// A design at another version than the listed one does not count.
	snapshot := GovernanceSnapshot{Designs: designs("DEC-1", "", ""), Decisions: decisions}
	references := ProjectGovernanceReferences(snapshot, "conveyor", attached, nil)
	if got := SelectClaimDecisionIDs(snapshot, references.Designs, "", ""); !slices.Equal(got, []string{"DEC-1"}) {
		t.Fatalf("listed version selected %v", got)
	}
	references.Designs[0].Version++
	if got := SelectClaimDecisionIDs(snapshot, references.Designs, "", ""); len(got) != 0 {
		t.Fatalf("another version selected %v", got)
	}
}
