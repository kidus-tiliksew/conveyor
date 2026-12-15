package httpapi

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// invalidTaskTitle answers each refused explicit title (req-intake-and-triage
// AC-1.3).
const invalidTaskTitle = "invalid_title"

// intakeTitleInput carries the optional explicit title of a creation request.
// Value is nil when the request states none. A title a request supplied with
// the wrong type, null included, is kept as a refusal, so every surface
// answers it in one place (req-intake-and-triage REQ-1, AC-1.3; DEC-176).
type intakeTitleInput struct {
	Value   *string
	typeErr string
}

// decodeIntakeTitleField reads title from a task request object. The name
// matches case-insensitively, as encoding/json matches the other intake
// fields, and two spellings of it are refused.
func decodeIntakeTitleField(fields map[string]json.RawMessage) intakeTitleInput {
	var input intakeTitleInput
	supplied := false
	for name, raw := range fields {
		if !strings.EqualFold(name, "title") {
			continue
		}
		if supplied {
			return intakeTitleInput{typeErr: "title is supplied more than once"}
		}
		supplied = true
		var value *string
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			input.typeErr = "title must be a string"
			continue
		}
		input.Value = value
	}
	return input
}

// intakeTitleArg reads title from MCP create_task arguments.
func intakeTitleArg(args map[string]any) intakeTitleInput {
	value, supplied := args["title"]
	if !supplied {
		return intakeTitleInput{}
	}
	title, ok := value.(string)
	if !ok {
		return intakeTitleInput{typeErr: "title must be a string"}
	}
	return intakeTitleInput{Value: &title}
}

// normalize returns the trimmed explicit title, nil when the request states
// none, or the refusal that records nothing.
func (t intakeTitleInput) normalize() (*string, *taskCreateError) {
	refusal := func(message string) *taskCreateError {
		return &taskCreateError{Status: http.StatusBadRequest, Code: invalidTaskTitle, Message: message}
	}
	if t.typeErr != "" {
		return nil, refusal(t.typeErr)
	}
	if t.Value == nil {
		return nil, nil
	}
	title, err := core.NormalizeTaskTitle(*t.Value)
	if err != nil {
		return nil, refusal(err.Error())
	}
	return &title, nil
}

// redactIntakeTitle redacts a title before it is stored or compared, and
// refuses when the stored secrets cannot be read. A placeholder can lengthen
// a title, so the bound applies again after the whole title is redacted
// (req-security-boundaries REQ-3; req-intake-and-triage AC-1.3).
func (s *Server) redactIntakeTitle(ctx context.Context, title string) (string, core.RedactionStats, error) {
	redacted, stats, err := redact.Text(ctx, s.redactionSecrets(), title)
	if err != nil {
		logged, _ := redact.New(nil).Redact(err.Error())
		log.Printf("task title redaction unavailable: %s", logged)
		return "", core.RedactionStats{}, &taskCreateError{Status: http.StatusServiceUnavailable, Message: "task title redaction is unavailable"}
	}
	return core.TruncateUTF8Bytes(redacted, core.MaxTaskTitleBytes), stats, nil
}

// retryTitle returns the form of a retry's explicit title that the stored
// title is compared with. A title that equals the stored one needs no secret
// read, so a matching retry still answers while the secrets are unreadable
// (req-intake-and-triage AC-1.3, AC-2.1).
func (s *Server) retryTitle(ctx context.Context, stored string, title *string) (*string, error) {
	if title == nil || *title == stored {
		return title, nil
	}
	redacted, _, err := s.redactIntakeTitle(ctx, *title)
	if err != nil {
		return nil, err
	}
	return &redacted, nil
}
