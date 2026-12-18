package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

var errRefusalCause = errors.New("work order o-1 is already claimed")

func statusStep(taskID string) *RefusalStep {
	return &RefusalStep{Actor: RefusalThisAgent, Text: "Read the task status.", Tool: `get_task_status({"task_id":"` + taskID + `"})`, Command: "conveyor task status " + taskID}
}

// A refusal's text is its message, and it unwraps to the error it replaces
// through any wrapper, so every errors.Is and errors.As check keeps its
// result (feature-refusal-next-step change 1).
func TestRefusalWrapsItsCause(t *testing.T) {
	refusal := NewRefusal(errRefusalCause, "work_order_already_claimed", "Work order o-1 already has a live claim.", "The current agent keeps the lease.", statusStep("t-1"))
	wrapped := fmt.Errorf("claim: %w", refusal)
	var got *Refusal
	if refusal.Error() != "Work order o-1 already has a live claim." || !errors.Is(wrapped, errRefusalCause) || !errors.As(wrapped, &got) || got != refusal || errors.Unwrap(refusal) != errRefusalCause {
		t.Fatalf("refusal=%q wrapped=%q", refusal, wrapped)
	}
}

// The body is the shared REST and structured shape: error holds the code,
// unused tool, command, and after are omitted, after is RFC 3339 UTC, and a
// refusal with no next step writes next_step null (DEC-184(2)).
func TestRefusalBodyJSON(t *testing.T) {
	after := time.Date(2026, 12, 18, 14, 0, 0, 0, time.FixedZone("EAT", 3*3600))
	for _, tc := range []struct {
		name string
		body RefusalBody
		want string
	}{
		{"full step", NewRefusal(errRefusalCause, "c", "M.", "U.", statusStep("t-1")).Body(),
			`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"this_agent","text":"Read the task status.","tool":"get_task_status({\"task_id\":\"t-1\"})","command":"conveyor task status t-1"}}`},
		{"text only", RefusalBody{Error: "c", Message: "M.", Unchanged: "U.", NextStep: &RefusalStep{Actor: RefusalOperator, Text: "Approve the plan."}},
			`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"operator","text":"Approve the plan."}}`},
		{"after", RefusalBody{Error: "c", Message: "M.", Unchanged: "U.", NextStep: &RefusalStep{Actor: RefusalFactory, Text: "Wait for the lease to end.", After: &after}},
			`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"factory","text":"Wait for the lease to end.","after":"2026-12-18T11:00:00Z"}}`},
		{"no step", RefusalBody{Error: "c", Message: "M.", Unchanged: "U. " + RefusalNoNextStep("t-1")},
			`{"error":"c","message":"M.","unchanged":"U. There is no next step. Read the task status with conveyor task status t-1.","next_step":null}`},
	} {
		raw, err := json.Marshal(tc.body)
		if err != nil || string(raw) != tc.want {
			t.Fatalf("%s: %s %v\nwant %s", tc.name, raw, err, tc.want)
		}
		parsed, ok := ParseRefusalBody(raw)
		if !ok || parsed.Error != tc.body.Error || (parsed.NextStep == nil) != (tc.body.NextStep == nil) {
			t.Fatalf("%s: round trip %+v %v", tc.name, parsed, ok)
		}
		if parsed.NextStep != nil && (parsed.NextStep.Text != tc.body.NextStep.Text || (parsed.NextStep.After == nil) != (tc.body.NextStep.After == nil) || parsed.NextStep.After != nil && !parsed.NextStep.After.Equal(*tc.body.NextStep.After)) {
			t.Fatalf("%s: step round trip %+v", tc.name, parsed.NextStep)
		}
	}
}

// The CLI and MCP texts hold every part: the message, what did not change,
// the actor in words, the step, any earliest time, and the invocation. The
// CLI uses the tool when no command exists and drops empty parentheses and a
// missing Next clause. MCP starts with the code and names both invocations
// (req-refusal-next-step AC-1.1, AC-1.2, AC-1.4, AC-1.5).
func TestRefusalTexts(t *testing.T) {
	after := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, field, command, tool string
		body                       RefusalBody
	}{
		{"command and tool", "", "Work order o-1 already has a live claim. The current agent keeps the lease. Next: You: Read the task status. (conveyor task status t-1)",
			`work_order_already_claimed: Work order o-1 already has a live claim. The current agent keeps the lease. Next: You: Read the task status. (tool get_task_status({"task_id":"t-1"}); command conveyor task status t-1)`,
			NewRefusal(errRefusalCause, "work_order_already_claimed", "Work order o-1 already has a live claim.", "The current agent keeps the lease.", statusStep("t-1")).Body()},
		{"tool only", "", `M. U. Next: Another agent: Release the order. (release_work_order({"work_order_id":"o-1"}))`,
			`c: M. U. Next: Another agent: Release the order. (tool release_work_order({"work_order_id":"o-1"}))`,
			RefusalBody{Error: "c", Message: "M.", Unchanged: "U.", NextStep: &RefusalStep{Actor: RefusalAnyAgent, Text: "Release the order.", Tool: `release_work_order({"work_order_id":"o-1"})`}}},
		{"no invocation and a time", "", "M. U. Next: Conveyor: Retry the merge. Not before 2026-12-18T11:00:00Z.",
			"c: M. U. Next: Conveyor: Retry the merge. Not before 2026-12-18T11:00:00Z.",
			RefusalBody{Error: "c", Message: "M.", Unchanged: "U.", NextStep: &RefusalStep{Actor: RefusalFactory, Text: "Retry the merge.", After: &after}}},
		{"operator with field", "outcome", "M. U. Next: The operator: Authorize one retry.",
			"c: M. Field: outcome. U. Next: The operator: Authorize one retry.",
			RefusalBody{Error: "c", Message: "M.", Unchanged: "U.", NextStep: &RefusalStep{Actor: RefusalOperator, Text: "Authorize one retry."}}},
		{"no step", "", "M. U. There is no next step. Read the task status with conveyor task status t-1.",
			"c: M. U. There is no next step. Read the task status with conveyor task status t-1.",
			RefusalBody{Error: "c", Message: "M.", Unchanged: "U. " + RefusalNoNextStep("t-1")}},
	} {
		if got := tc.body.CommandText(); got != tc.command {
			t.Errorf("%s CLI:\n got %s\nwant %s", tc.name, got, tc.command)
		}
		if got := tc.body.ToolText(tc.field); got != tc.tool {
			t.Errorf("%s MCP:\n got %s\nwant %s", tc.name, got, tc.tool)
		}
	}
	for actor, words := range map[RefusalActor]string{RefusalThisAgent: "You", RefusalAnyAgent: "Another agent", RefusalOperator: "The operator", RefusalFactory: "Conveyor", "someone": ""} {
		if actor.Words() != words || actor.Valid() != (words != "") {
			t.Errorf("actor %q words %q", actor, actor.Words())
		}
	}
}

// ParseRefusalBody reads only a complete refusal: plain text, malformed or
// partial JSON, an older {error, message} body, a body without an explicit
// next_step, and a step without a known actor or text are not refusals.
func TestParseRefusalBodyRequiresTheCompleteShape(t *testing.T) {
	for _, body := range []string{
		"work order o-1 is already claimed",
		`{"error":"c","message":"M.","unchanged":"U.","next_step":`,
		`{"error":"c","message":"M."}`,
		`{"error":"c","message":"M.","unchanged":"U."}`,
		`{"error":"","message":"M.","unchanged":"U.","next_step":null}`,
		`{"error":"Not A Code","message":"M.","unchanged":"U.","next_step":null}`,
		`{"error":"c","message":"","unchanged":"U.","next_step":null}`,
		`{"error":"c","message":"M.","unchanged":"","next_step":null}`,
		`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"someone","text":"T."}}`,
		`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"operator","text":""}}`,
		`{"error":"c","message":"M.","unchanged":"U.","next_step":{"actor":"operator","text":"T.","after":"tomorrow"}}`,
		`["error"]`,
	} {
		if parsed, ok := ParseRefusalBody([]byte(body)); ok {
			t.Errorf("%s parsed as %+v", body, parsed)
		}
	}
	if _, ok := ParseRefusalBody([]byte(`{"error":"c","message":"M.","unchanged":"U.","next_step":null,"code":"c","field":"f"}`)); !ok {
		t.Fatal("a refusal body with extra fields was not read")
	}
}
