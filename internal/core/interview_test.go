package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const interviewJSON = `{"project_kind":"existing","repository":"app","existing_behavior":" Ships\u00e9 \n","preservation_notes":["Keep it"],
"questions":[{"id":"q1","topic":"Buyers","text":"Who?","choices":[{"id":"a","text":"Shops"},{"id":"b","text":"People"}],"status":"answered","answer":{"choice_id":"a","text":null}},
{"id":"q2","topic":"Refunds","text":"Who refunds?","choices":[],"status":"skipped","answer":null},
{"id":"q3","topic":"Hours","text":"When?","choices":[],"status":"pending","answer":null}],
"current_question_id":"q3",
"requirements":[{"id":"r1","parent_id":null,"text":"Buy","acceptance_criteria":[{"id":"c1","text":"Paid"}]},{"id":"r2","parent_id":"r1","text":"Pay","acceptance_criteria":[]}],
"decisions":[{"id":"d1","statement":"One store","rationale":"","requirement_ids":["r1"],"storage_notes":"","dependency_notes":""}],
"proposed_mode":{"mode":"ask","scope":"workspace"}}`

func TestParseInterviewState(t *testing.T) {
	state, err := ParseInterviewState([]byte(interviewJSON))
	if err != nil {
		t.Fatal(err)
	}
	if state.ExistingBehavior != " Ships\u00e9 \n" || state.Questions[0].Choices[1].ID != "b" || *state.Requirements[1].ParentID != "r1" {
		t.Fatalf("state = %+v", state)
	}
	if topics := state.UndecidedTopics(); !reflect.DeepEqual(topics, []InterviewUndecidedTopic{{Topic: "Refunds", QuestionID: "q2"}}) {
		t.Fatalf("undecided topics = %+v", topics)
	}
	raw, err := EncodeInterviewState(state)
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := DecodeInterviewState(raw); err != nil || !reflect.DeepEqual(stored, state) {
		t.Fatalf("stored = %+v, %v", stored, err)
	}

	chain := func(depth int) string {
		var nodes []string
		for i := range depth {
			parent := "null"
			if i > 0 {
				parent = fmt.Sprintf(`"n%d"`, i-1)
			}
			nodes = append(nodes, fmt.Sprintf(`{"id":"n%d","parent_id":%s,"text":"x","acceptance_criteria":[]}`, i, parent))
		}
		return `"requirements":[` + strings.Join(nodes, ",") + `,{"id":"r1","parent_id":null`
	}
	if _, err := ParseInterviewState([]byte(strings.Replace(interviewJSON, `"requirements":[{"id":"r1","parent_id":null`, chain(InterviewMaxRequirementDepth), 1))); err != nil {
		t.Fatalf("a tree of the largest depth: %v", err)
	}
	for name, change := range map[string][2]string{
		"missing field":            {`"repository":"app",`, ``},
		"missing nested field":     {`"topic":"Refunds",`, ``},
		"null list":                {`"preservation_notes":["Keep it"]`, `"preservation_notes":null`},
		"null entry":               {`["Keep it"]`, `[null]`},
		"unknown field":            {`"repository":"app"`, `"repository":"app","extra":1`},
		"written undecided topics": {`"repository":"app"`, `"repository":"app","undecided_topics":[]`},
		"field in another case":    {`"repository":"app"`, `"repository":"app","Repository":"other"`},
		"repeated field":           {`"repository":"app"`, `"repository":"app","repository":"other"`},
		"wrong type":               {`"repository":"app"`, `"repository":7`},
		"project kind":             {`"project_kind":"existing"`, `"project_kind":"old"`},
		"blank text":               {`"text":"Buy"`, `"text":" "`},
		"NUL":                      {`"text":"Buy"`, `"text":"a\u0000"`},
		"long text":                {`"text":"Buy"`, `"text":"` + strings.Repeat("a", InterviewTextMaxBytes+1) + `"`},
		"bad ID":                   {`"id":"r2"`, `"id":"r 2"`},
		"repeated question ID":     {`"id":"q2"`, `"id":"q1"`},
		"repeated choice ID":       {`"id":"b"`, `"id":"a"`},
		"repeated requirement ID":  {`"id":"r2"`, `"id":"r1"`},
		"unknown parent":           {`"parent_id":"r1"`, `"parent_id":"r9"`},
		"own parent":               {`"parent_id":"r1"`, `"parent_id":"r2"`},
		"cycle":                    {`"id":"r1","parent_id":null`, `"id":"r1","parent_id":"r2"`},
		"too deep":                 {`"requirements":[{"id":"r1","parent_id":null`, chain(InterviewMaxRequirementDepth + 1)},
		"unknown decision link":    {`"requirement_ids":["r1"]`, `"requirement_ids":["r9"]`},
		"repeated decision link":   {`"requirement_ids":["r1"]`, `"requirement_ids":["r1","r1"]`},
		"two answers":              {`"choice_id":"a","text":null`, `"choice_id":"a","text":"b"`},
		"empty answer":             {`"choice_id":"a","text":null`, `"choice_id":null,"text":null`},
		"unknown choice":           {`"choice_id":"a"`, `"choice_id":"z"`},
		"answer on a skip":         {`"status":"skipped","answer":null`, `"status":"skipped","answer":{"choice_id":null,"text":"x"}`},
		"answered without answer":  {`"status":"skipped"`, `"status":"answered"`},
		"unknown status":           {`"status":"skipped"`, `"status":"later"`},
		"current answered":         {`"current_question_id":"q3"`, `"current_question_id":"q1"`},
		"two current questions":    {`"current_question_id":"q3"`, `"current_question_id":["q3","q2"]`},
		"unknown mode":             {`"mode":"ask"`, `"mode":"free"`},
		"task mode":                {`"scope":"workspace"`, `"scope":"task"`},
		"too many choices":         {`"choices":[]`, `"choices":[` + strings.Repeat(`{"id":"a","text":"x"},`, InterviewMaxChoices) + `{"id":"b","text":"x"}]`},
		"invalid UTF-8":            {`"text":"Buy"`, "\"text\":\"\xff\""},
	} {
		changed := strings.Replace(interviewJSON, change[0], change[1], 1)
		if changed == interviewJSON {
			t.Fatalf("%s changes nothing", name)
		}
		if _, err := ParseInterviewState([]byte(changed)); !errors.Is(err, ErrInterviewInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, raw := range []string{``, `null`, `[]`, `{}`, `7`, interviewJSON + `{}`} {
		if _, err := ParseInterviewState([]byte(raw)); !errors.Is(err, ErrInterviewInvalid) {
			t.Errorf("%.20q: %v", raw, err)
		}
	}
	big, _ := json.Marshal(strings.Repeat("a", InterviewStateMaxBytes))
	if _, err := ParseInterviewState(big); !errors.Is(err, ErrInterviewInvalid) {
		t.Errorf("large state: %v", err)
	}
}
