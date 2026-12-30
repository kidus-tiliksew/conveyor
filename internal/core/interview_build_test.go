package core

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestInterviewDecisionDetailsAreOptional(t *testing.T) {
	encode := func(decision string) []byte {
		return []byte(`{"project_kind":"new","repository":"app","existing_behavior":"","preservation_notes":[],"questions":[],"current_question_id":null,"requirements":[{"id":"r","parent_id":null,"text":"T","acceptance_criteria":[]}],"decisions":[{"id":"d","statement":"S","rationale":"R","requirement_ids":["r"],"storage_notes":"","dependency_notes":""` + decision + `}],"proposed_mode":null}`)
	}
	old, err := ParseInterviewState(encode(""))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncodeInterviewState(old)
	if err != nil || strings.Contains(string(raw), "effects") || strings.Contains(string(raw), "kind\":\"standard") {
		t.Fatalf("an old draft gained a field: %s, %v", raw, err)
	}
	full, err := ParseInterviewState(encode(`,"kind":"architecture","summary":"s","alternatives_rejected":"a","effects":{"cost":"c"},"target_state":"t","transition_rules":"u","rollback_plan":"v"`))
	if err != nil {
		t.Fatal(err)
	}
	want := InterviewDecision{ID: "d", Statement: "S!", Rationale: "R!", RequirementIDs: []string{"r"}, StorageNotes: "!", DependencyNotes: "!", Kind: DecisionArchitecture, Summary: "s!", AlternativesRejected: "a!",
		Effects: &InterviewDecisionEffects{Requirements: "!", Cost: "c!", DataAccess: "!", IrreversibleActs: "!"}, TargetState: "t!", TransitionRules: "u!", RollbackPlan: "v!"}
	if got := full.MapText(func(s string) string { return s + "!" }).Decisions[0]; !reflect.DeepEqual(got, want) || full.Decisions[0].Effects.Cost != "c" {
		t.Fatalf("mapped %+v, source effects %+v", got, full.Decisions[0].Effects)
	}
	for _, bad := range []string{`,"kind":"other"`, `,"author_kind":"human"`, `,"effects":{"other":"x"}`, `,"summary":1`, `,"effects":{"cost":"a\nCost: b"}`, `,"summary":null`} {
		if _, err := ParseInterviewState(encode(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestInterviewCorpusMapping(t *testing.T) {
	root, long := "r-1", strings.Repeat("é", 300)
	interview := Interview{ID: "int_1", WorkspaceID: "alpha", State: InterviewState{Requirements: []InterviewRequirement{
		{ID: "r-2", ParentID: &root, Text: "Same text"}, {ID: "r-1", Text: "Same text"}, {ID: "r-3", Text: long},
	}}}
	mapped := interview.CorpusRequirements()
	if mapped[0].LocalID != "r-1" || mapped[1].ParentID != mapped[0].ID || mapped[0].ID == mapped[1].ID || !reflect.DeepEqual(mapped, interview.CorpusRequirements()) {
		t.Fatalf("mapped = %+v", mapped)
	}
	other := interview
	other.ID = "int_2"
	if other.CorpusRequirementIDs()["r-1"] == mapped[0].ID {
		t.Fatal("two interviews share a requirement ID")
	}
	if len(mapped[2].Title) > 200 || !strings.HasSuffix(mapped[2].Title, "…") || mapped[2].Statements[0].Statement != long {
		t.Fatalf("long title = %q", mapped[2].Title)
	}
	tasks := interview.CorpusTasks(mapped)
	if len(tasks) != 2 || !reflect.DeepEqual(tasks[0].RequirementIDs, []string{mapped[0].ID, mapped[1].ID}) || len(tasks[1].Title) > MaxTaskTitleBytes {
		t.Fatalf("tasks = %+v", tasks)
	}
}

// Only a claim that names exactly the draft links takes the document IDs, so a
// mapping never turns an open effect into a ruled out one.
func TestInterviewEffectsKeepTheirMeaning(t *testing.T) {
	corpus := map[string]string{"a": "req-a", "a-b": "req-b"}
	for line, assessed := range map[string]bool{
		"None. No money is spent for a and a-b.": true,
		"none. no money is spent for `a-b`, a":   true,
		"None. No money is spent for a.":         false,
		"None. No money is spent for a, a-b, c.": false,
		"None.":                                  false,
		"Free.":                                  false,
	} {
		decision, missing := InterviewDecision{Statement: "Sort the list.", Rationale: "R", AlternativesRejected: "A", Summary: "S", Kind: DecisionStandard, RequirementIDs: []string{"a-b", "a"}, Effects: &InterviewDecisionEffects{
			Requirements: "None. No confirmed requirement changes for a, a-b.", Cost: line,
			DataAccess: "None. Nobody gains or loses access to data for a, a-b.", IrreversibleActs: "None. A later commit restores the present state without loss for a, a-b.",
		}}.CorpusDecision(corpus)
		if policy := AssessDecisionSafety(decision, "app"); len(missing) != 0 || (policy.SafetyAssessed && len(policy.Stops) == 0) != assessed {
			t.Errorf("%q: missing %v, policy %+v", line, missing, policy)
		}
	}
	if _, missing := (InterviewDecision{Statement: "S", Rationale: "R", AlternativesRejected: "A", Summary: "S", Kind: DecisionStandard, Effects: &InterviewDecisionEffects{Cost: "Free.", DataAccess: " "}}).CorpusDecision(corpus); !reflect.DeepEqual(missing, []string{"effects.requirements", "effects.data_access", "effects.irreversible_acts"}) {
		t.Fatalf("missing effects = %v", missing)
	}
	bare, missing := InterviewDecision{Statement: "S"}.CorpusDecision(corpus)
	if want := []string{"kind", "summary", "rationale", "alternatives_rejected", "effects.requirements", "effects.cost", "effects.data_access", "effects.irreversible_acts"}; !reflect.DeepEqual(missing, want) || strings.Contains(bare.Context, "None.") {
		t.Fatalf("missing = %v, decision %+v", missing, bare)
	}
}

func TestInterviewDecisionAuthors(t *testing.T) {
	saved := func(decisions []InterviewDecision, authors map[string]DecisionParty) Interview {
		return Interview{State: InterviewState{Decisions: decisions}, DecisionAuthors: authors}
	}
	previous := saved([]InterviewDecision{{ID: "mine", Statement: "1"}, {ID: "theirs", Statement: "1"}, {ID: "unknown", Statement: "1"}, {ID: "gone"}}, map[string]DecisionParty{"mine": DecisionHuman, "theirs": DecisionFactory, "gone": DecisionHuman})
	next := func(text string) InterviewState {
		return InterviewState{Decisions: []InterviewDecision{{ID: "mine", Statement: text}, {ID: "theirs", Statement: text}, {ID: "unknown", Statement: text}, {ID: "new"}}}
	}
	for _, c := range []struct {
		text   string
		writer DecisionParty
		want   map[string]DecisionParty
	}{
		{"1", DecisionHuman, map[string]DecisionParty{"mine": DecisionHuman, "theirs": DecisionFactory, "new": DecisionHuman}},
		{"1", DecisionFactory, map[string]DecisionParty{"mine": DecisionHuman, "theirs": DecisionFactory, "new": DecisionFactory}},
		{"2", DecisionHuman, map[string]DecisionParty{"mine": DecisionHuman, "theirs": DecisionFactory, "new": DecisionHuman}},
		{"2", DecisionFactory, map[string]DecisionParty{"mine": DecisionFactory, "theirs": DecisionFactory, "unknown": DecisionFactory, "new": DecisionFactory}},
	} {
		got := AttributeDecisions(previous, next(c.text), c.writer)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("text %s by %s: %v, want %v", c.text, c.writer, got, c.want)
		}
	}
	raw, err := EncodeStoredInterview(InterviewState{ProjectKind: InterviewProjectNew, Decisions: []InterviewDecision{{ID: "mine", Statement: "1"}}}, map[string]DecisionParty{"mine": DecisionHuman})
	var read Interview
	if err != nil || read.DecodeStoredInterview(raw) != nil || !reflect.DeepEqual(read.DecisionAuthors, map[string]DecisionParty{"mine": DecisionHuman}) {
		t.Fatalf("stored %s: %+v, %v", raw, read.DecisionAuthors, err)
	}
	// The author is the store's own record and never part of what a client reads.
	if shown, _ := json.Marshal(read); strings.Contains(string(shown), "decision_authors") {
		t.Fatalf("interview = %s", shown)
	}
}
