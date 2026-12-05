package core

import (
	"strings"
	"testing"
)

func TestValidateSubmissionGovernanceDispositions(t *testing.T) {
	t.Parallel()
	over := strings.Repeat("x", SubmissionGovernanceReasonMaxBytes+1)
	for _, test := range []struct {
		name  string
		in    []SubmissionGovernanceDisposition
		want  string
		allow bool
	}{
		{name: "nil", allow: true},
		{name: "empty", in: []SubmissionGovernanceDisposition{}, allow: true},
		{name: "attach", in: []SubmissionGovernanceDisposition{{DesignID: "d1", Disposition: SubmissionGovernanceAttach}}, allow: true},
		{name: "skip with reason", in: []SubmissionGovernanceDisposition{{DesignID: "d1", Disposition: SubmissionGovernanceSkip, Reason: "invariants do not apply"}}, allow: true},
		{name: "empty design_id", in: []SubmissionGovernanceDisposition{{Disposition: SubmissionGovernanceAttach}}, want: "design_id is required"},
		{name: "blank design_id", in: []SubmissionGovernanceDisposition{{DesignID: "  ", Disposition: SubmissionGovernanceAttach}}, want: "design_id is required"},
		{name: "unknown disposition", in: []SubmissionGovernanceDisposition{{DesignID: "d1", Disposition: "hold"}}, want: `unknown governance disposition "hold"`},
		{name: "repeated design_id", in: []SubmissionGovernanceDisposition{
			{DesignID: "d1", Disposition: SubmissionGovernanceAttach},
			{DesignID: " d1 ", Disposition: SubmissionGovernanceSkip, Reason: "later"},
		}, want: `repeated design_id "d1"`},
		{name: "empty skip reason", in: []SubmissionGovernanceDisposition{{DesignID: "d1", Disposition: SubmissionGovernanceSkip, Reason: "  "}}, want: "skip reason is required"},
		{name: "reason over 1000 bytes", in: []SubmissionGovernanceDisposition{{DesignID: "d1", Disposition: SubmissionGovernanceSkip, Reason: over}}, want: "reason exceeds 1000 bytes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateSubmissionGovernanceDispositions(test.in)
			if test.allow {
				if err != nil {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err == nil || err.Error() != test.want {
				t.Fatalf("err=%v want %q", err, test.want)
			}
		})
	}
}

func TestSubmissionGovernanceCandidatesOmitsActiveAndKeepsOrder(t *testing.T) {
	t.Parallel()
	matches := []GovernedDesignMatch{
		{Design: GovernanceDesignContext{ID: "a", Title: "A", Version: 1}, MatchingPaths: []string{"b.go", "a.go"}},
		{Design: GovernanceDesignContext{ID: "b", Title: "B", Version: 2}, MatchingPaths: []string{"c.go"}},
		{Design: GovernanceDesignContext{ID: "c", Title: "C", Version: 3}, MatchingPaths: []string{"d.go"}},
	}
	got := SubmissionGovernanceCandidates(matches, map[string]int{"b": 2})
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "c" {
		t.Fatalf("got=%+v", got)
	}
	if got[0].Title != "A" || got[0].Version != 1 || strings.Join(got[0].MatchingPaths, ",") != "b.go,a.go" {
		t.Fatalf("candidate=%+v", got[0])
	}
}

func TestValidateSubmissionGovernanceCandidateMembership(t *testing.T) {
	t.Parallel()
	candidates := []SubmissionGovernanceCandidate{{ID: "keep"}, {ID: "also"}}
	if err := ValidateSubmissionGovernanceCandidateMembership(nil, candidates); err != nil {
		t.Fatal(err)
	}
	err := ValidateSubmissionGovernanceCandidateMembership([]SubmissionGovernanceDisposition{{DesignID: "missing", Disposition: SubmissionGovernanceSkip, Reason: "no"}}, candidates)
	if err == nil || !strings.Contains(err.Error(), `design_id "missing"`) || !strings.Contains(err.Error(), "keep, also") {
		t.Fatalf("err=%v", err)
	}
	err = ValidateSubmissionGovernanceCandidateMembership([]SubmissionGovernanceDisposition{{DesignID: "keep", Disposition: SubmissionGovernanceAttach}}, nil)
	if err == nil || !strings.Contains(err.Error(), "candidates: ") || !strings.Contains(err.Error(), `"keep"`) {
		t.Fatalf("empty candidates err=%v", err)
	}
}
