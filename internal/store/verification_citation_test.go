package store

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsection"
)

func TestDesignCitationResolvesOutlineIDOrExactHeading(t *testing.T) {
	const documentID = "component-citation"
	raw := "## Cutover\nThe body phrase unique-body-phrase is not a heading.\n## Same\none\n## Same\ntwo\n"
	raw += strings.Repeat("## Later\npage\n", 12)
	long := strings.Repeat("H", 4<<10+1)
	raw += "## " + long + "\nbeyond the outline heading limit\n"
	raw += "## Caf\xff\ninvalid byte in the heading\n"
	raw += "```\n## Fenced only\n```\n"
	cleaned, sections := docsection.Parse(raw)
	id := func(heading string, nth int) string {
		t.Helper()
		seen := 0
		for _, section := range sections {
			if section.Heading == heading {
				if seen == nth {
					return section.ID
				}
				seen++
			}
		}
		t.Fatalf("heading %q occurrence %d missing", heading, nth)
		return ""
	}
	cutover := id("Cutover", 0)
	firstSame := id("Same", 0)
	secondSame := id("Same", 1)
	later := id("Later", 11)
	full := id(long, 0)
	if full == "" || later == "" {
		t.Fatal("expected later and long headings")
	}
	invalidHeading := ""
	for _, section := range sections {
		if strings.HasPrefix(section.Heading, "Caf") {
			invalidHeading = section.Heading
		}
	}
	if !strings.Contains(invalidHeading, "\uFFFD") {
		t.Fatalf("invalid heading was not cleaned: %q", invalidHeading)
	}
	order := core.WorkOrder{GovernanceSnapshot: &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{
		ID: documentID, Version: 8, Content: raw,
	}}}}
	authority := VerificationAuthoritySnapshot{}
	cite := func(version int, sectionID string) VerificationCitation {
		return VerificationCitation{DocumentID: documentID, Version: version, SectionID: sectionID}
	}
	if !verificationCitationResolves(cite(8, cutover), authority, order, true) {
		t.Fatal("copied outline id did not resolve")
	}
	if !verificationCitationResolves(cite(8, later), authority, order, true) {
		t.Fatal("id past the first outline page did not resolve")
	}
	if !verificationCitationResolves(cite(8, "Cutover"), authority, order, true) {
		t.Fatal("exact heading did not resolve")
	}
	if !verificationCitationResolves(cite(8, "Same"), authority, order, true) || firstSame == secondSame {
		t.Fatal("duplicate heading did not resolve through either id")
	}
	if !verificationCitationResolves(cite(8, firstSame), authority, order, true) || !verificationCitationResolves(cite(8, secondSame), authority, order, true) {
		t.Fatal("duplicate heading ids did not both resolve")
	}
	if !verificationCitationResolves(cite(8, long), authority, order, true) {
		t.Fatal("full heading past the outline limit did not resolve")
	}
	if !verificationCitationResolves(cite(8, invalidHeading), authority, order, true) {
		t.Fatal("cleaned heading did not resolve")
	}
	if cleaned == raw {
		t.Fatal("invalid UTF-8 was not replaced")
	}
	refused := []VerificationCitation{
		cite(8, ""),
		cite(8, "unique-body-phrase"),
		cite(8, "Fenced only"),
		cite(8, long[:4<<10]),
		cite(8, "Cutove"),
		cite(8, "s99"),
		cite(8, "s01"),
		cite(9, cutover),
		{DocumentID: "missing-design", Version: 8, SectionID: cutover},
	}
	for _, citation := range refused {
		if verificationCitationResolves(citation, authority, order, true) {
			t.Fatalf("citation %+v resolved", citation)
		}
	}
	if verificationCitationResolves(cite(8, cutover), authority, order, false) {
		t.Fatal("a finding accepted a design citation")
	}
	preamble := "# Title\nintro only\n## One\nbody\n"
	order.GovernanceSnapshot.Designs[0].Content = preamble
	_, preambleSections := docsection.Parse(preamble)
	if preambleSections[0].Heading != "" || !verificationCitationResolves(cite(8, preambleSections[0].ID), authority, order, true) {
		t.Fatal("preamble id did not resolve")
	}
	if verificationCitationResolves(cite(8, ""), authority, order, true) {
		t.Fatal("empty citation matched the empty preamble heading")
	}
	plain := "no heading here\n"
	order.GovernanceSnapshot.Designs[0].Content = plain
	_, plainSections := docsection.Parse(plain)
	if len(plainSections) != 1 || !verificationCitationResolves(cite(8, plainSections[0].ID), authority, order, true) {
		t.Fatal("heading-free document id did not resolve")
	}
	order.GovernanceSnapshot.Designs[0].Content = ""
	if verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("empty document resolved")
	}
	headed := "## s9\nbody mentions s0\n"
	order.GovernanceSnapshot.Designs[0].Content = headed
	if !verificationCitationResolves(cite(8, "s9"), authority, order, true) {
		t.Fatal("heading equal to another id did not resolve")
	}
	if !verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("the only outline id did not resolve")
	}
	if verificationCitationResolves(cite(8, "s1"), authority, order, true) {
		t.Fatal("s1 matched the s9 heading or the s0 id")
	}
	order.GovernanceSnapshot.Designs[0].Content = "## s10\nbody has s1 inside s10 and s100\n"
	if !verificationCitationResolves(cite(8, "s10"), authority, order, true) || !verificationCitationResolves(cite(8, "s0"), authority, order, true) {
		t.Fatal("s10 heading or its outline id did not resolve")
	}
	if verificationCitationResolves(cite(8, "s1"), authority, order, true) || verificationCitationResolves(cite(8, "s100"), authority, order, true) {
		t.Fatal("s1 prefix-matched s10 or s100")
	}
	plan := &core.SpecVersion{Version: 3, Content: "done when DC-2 holds"}
	planOrder := core.WorkOrder{}
	planAuthority := VerificationAuthoritySnapshot{Plan: plan}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "approved_plan", Version: 3, SectionID: "DC-2"}, planAuthority, planOrder, false) {
		t.Fatal("plan section id did not resolve")
	}
	if verificationCitationResolves(VerificationCitation{DocumentID: "approved_plan", Version: 3, SectionID: "DC-9"}, planAuthority, planOrder, false) {
		t.Fatal("missing plan section resolved")
	}
	requirementOrder := core.WorkOrder{ServedRequirementSnapshot: []core.ServedRequirementContext{{
		ID: "req-citation", Version: 4,
		Statements: []core.RequirementStatement{{ID: "REQ-1", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1"}}}},
	}}}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 4, SectionID: "REQ-1"}, authority, requirementOrder, false) {
		t.Fatal("requirement statement did not resolve")
	}
	if !verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 4, SectionID: "AC-1.1"}, authority, requirementOrder, false) {
		t.Fatal("acceptance criterion did not resolve")
	}
	if verificationCitationResolves(VerificationCitation{DocumentID: "req-citation", Version: 5, SectionID: "REQ-1"}, authority, requirementOrder, false) {
		t.Fatal("wrong requirement version resolved")
	}
	if !utf8.ValidString(cleaned) {
		t.Fatal("cleaned content is not valid UTF-8")
	}
}
