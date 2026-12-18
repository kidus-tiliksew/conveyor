package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RefusalActor names who takes a refusal's next step
// (req-refusal-next-step AC-1.1; DEC-184(1)).
type RefusalActor string

const (
	// RefusalThisAgent is the agent or person that made the refused call.
	RefusalThisAgent RefusalActor = "this_agent"
	// RefusalAnyAgent is another agent session.
	RefusalAnyAgent RefusalActor = "any_agent"
	// RefusalOperator is a person who operates the workspace.
	RefusalOperator RefusalActor = "operator"
	// RefusalFactory is Conveyor itself, after a wait.
	RefusalFactory RefusalActor = "factory"
)

// Words is the actor as a reader sees it in refusal text.
func (a RefusalActor) Words() string {
	switch a {
	case RefusalThisAgent:
		return "You"
	case RefusalAnyAgent:
		return "Another agent"
	case RefusalOperator:
		return "The operator"
	case RefusalFactory:
		return "Conveyor"
	}
	return ""
}

// Valid reports whether a is one of the four actors.
func (a RefusalActor) Valid() bool { return a.Words() != "" }

// RefusalStep is the one next step of a refusal and who takes it. Tool and
// Command name the invocation with the real task or work order ID in place
// (req-refusal-next-step AC-1.5). After is the earliest time the step can
// succeed, in UTC.
type RefusalStep struct {
	Actor   RefusalActor
	Text    string
	Tool    string
	Command string
	After   *time.Time
}

type refusalStepWire struct {
	Actor   RefusalActor `json:"actor"`
	Text    string       `json:"text"`
	Tool    string       `json:"tool,omitempty"`
	Command string       `json:"command,omitempty"`
	After   string       `json:"after,omitempty"`
}

// MarshalJSON writes the step with After as an RFC 3339 UTC time and omits an
// unused tool, command, or time.
func (s RefusalStep) MarshalJSON() ([]byte, error) {
	wire := refusalStepWire{Actor: s.Actor, Text: s.Text, Tool: s.Tool, Command: s.Command}
	if s.After != nil {
		wire.After = s.After.UTC().Format(time.RFC3339)
	}
	return json.Marshal(wire)
}

// UnmarshalJSON reads a step and refuses one without a known actor, without
// text, or with an After that is not an RFC 3339 time.
func (s *RefusalStep) UnmarshalJSON(data []byte) error {
	var wire refusalStepWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if !wire.Actor.Valid() || strings.TrimSpace(wire.Text) == "" {
		return errors.New("refusal next_step needs a known actor and text")
	}
	step := RefusalStep{Actor: wire.Actor, Text: wire.Text, Tool: wire.Tool, Command: wire.Command}
	if wire.After != "" {
		after, err := time.Parse(time.RFC3339, wire.After)
		if err != nil {
			return fmt.Errorf("refusal next_step after: %w", err)
		}
		after = after.UTC()
		step.After = &after
	}
	*s = step
	return nil
}

// Refusal is a refused request that states what happened, what did not
// change, and the one next step with who takes it, under a stable code
// (req-refusal-next-step REQ-1, AC-1.1, AC-1.3; DEC-184(1), (2);
// feature-refusal-next-step change 1). It wraps the error it replaces, so
// every errors.Is and errors.As check on that error keeps its result. The
// cause is never written to a response.
type Refusal struct {
	Code      string
	Message   string
	Unchanged string
	NextStep  *RefusalStep
	cause     error
}

// NewRefusal wraps cause in a refusal. A nil next step means the refusal has
// no next step; its producer then ends unchanged with RefusalNoNextStep
// (req-refusal-next-step AC-1.2).
func NewRefusal(cause error, code, message, unchanged string, next *RefusalStep) *Refusal {
	return &Refusal{Code: code, Message: message, Unchanged: unchanged, NextStep: next, cause: cause}
}

// Error is the refusal's message, so a caller that prints the error shows
// what happened and no internal detail.
func (r *Refusal) Error() string { return r.Message }

// Unwrap returns the error the refusal replaces.
func (r *Refusal) Unwrap() error { return r.cause }

// Body is the refusal as REST and MCP structured content carry it.
func (r *Refusal) Body() RefusalBody {
	return RefusalBody{Error: r.Code, Message: r.Message, Unchanged: r.Unchanged, NextStep: r.NextStep}
}

// RefusalNoNextStep is the sentence that ends the unchanged text of a refusal
// with no next step. It names the task status read with the real task ID
// (req-refusal-next-step AC-1.2, AC-1.5).
func RefusalNoNextStep(taskID string) string {
	return "There is no next step. Read the task status with conveyor task status " + taskID + "."
}

// RefusalBody is the shared refusal shape: the REST body and the MCP
// structured content (DEC-184(2)). The error key holds the code, as clients
// read it today. next_step is null when the refusal has no next step.
type RefusalBody struct {
	Error     string       `json:"error"`
	Message   string       `json:"message"`
	Unchanged string       `json:"unchanged"`
	NextStep  *RefusalStep `json:"next_step"`
}

// ParseRefusalBody reads a complete refusal body. It reports false for any
// other body: plain text, malformed JSON, a body without a code, message, or
// unchanged text, a body without an explicit next_step, or one whose step is
// not valid. A reader then keeps the body as the server sent it.
func ParseRefusalBody(data []byte) (RefusalBody, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return RefusalBody{}, false
	}
	for _, key := range []string{"error", "message", "unchanged", "next_step"} {
		if _, ok := fields[key]; !ok {
			return RefusalBody{}, false
		}
	}
	var body RefusalBody
	if err := json.Unmarshal(data, &body); err != nil {
		return RefusalBody{}, false
	}
	if !refusalCode(body.Error) || strings.TrimSpace(body.Message) == "" || strings.TrimSpace(body.Unchanged) == "" {
		return RefusalBody{}, false
	}
	return body, true
}

// refusalCode reports whether code is a stable refusal code: lower-case
// letters, digits, and underscores, starting with a letter.
func refusalCode(code string) bool {
	if code == "" || code[0] < 'a' || code[0] > 'z' {
		return false
	}
	return strings.Trim(code, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// stepText renders "<Actor>: <text>" and the earliest time when one is set.
func (s *RefusalStep) stepText() string {
	text := s.Actor.Words() + ": " + strings.TrimSpace(s.Text)
	if s.After != nil {
		text += " Not before " + s.After.UTC().Format(time.RFC3339) + "."
	}
	return text
}

// CommandText is the refusal as the CLI prints it after "error: ":
// "<message> <unchanged> Next: <step> (<command>)". The tool invocation
// stands in for a missing command, empty parentheses are dropped, and a
// refusal with no next step drops the Next clause (DEC-184(2)).
func (b RefusalBody) CommandText() string {
	parts := []string{strings.TrimSpace(b.Message)}
	if unchanged := strings.TrimSpace(b.Unchanged); unchanged != "" {
		parts = append(parts, unchanged)
	}
	if b.NextStep != nil {
		next := "Next: " + b.NextStep.stepText()
		invocation := b.NextStep.Command
		if invocation == "" {
			invocation = b.NextStep.Tool
		}
		if invocation != "" {
			next += " (" + invocation + ")"
		}
		parts = append(parts, next)
	}
	return strings.Join(parts, " ")
}

// ToolText is the refusal as one MCP text item carries it: "<code>:
// <message>", the field when one is named, what did not change, and the next
// step with its actor and every invocation. The text holds every part by
// itself (req-refusal-next-step AC-1.4; component-mcp-protocol).
func (b RefusalBody) ToolText(field string) string {
	parts := []string{b.Error + ": " + strings.TrimSpace(b.Message)}
	if field != "" {
		parts = append(parts, "Field: "+field+".")
	}
	if unchanged := strings.TrimSpace(b.Unchanged); unchanged != "" {
		parts = append(parts, unchanged)
	}
	if b.NextStep != nil {
		next := "Next: " + b.NextStep.stepText()
		var invocations []string
		if b.NextStep.Tool != "" {
			invocations = append(invocations, "tool "+b.NextStep.Tool)
		}
		if b.NextStep.Command != "" {
			invocations = append(invocations, "command "+b.NextStep.Command)
		}
		if len(invocations) > 0 {
			next += " (" + strings.Join(invocations, "; ") + ")"
		}
		parts = append(parts, next)
	}
	return strings.Join(parts, " ")
}
