package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The task recover refusal names the step the task is at, keeps the offered
// commands as the operator's one step, and names the status read when the
// task offers none (req-refusal-next-step AC-1.1, AC-1.2, AC-1.5; DEC-184(1)).
func TestTaskRecoverRefusalSteps(t *testing.T) {
	merge := nextaction.Choice{ID: "merge", Path: "/v1/tasks/t-9/merge"}
	changes := nextaction.Choice{ID: "request_changes", Path: "/v1/tasks/t-9/request-changes"}
	for _, tc := range []struct {
		name    string
		action  nextaction.NextAction
		code    string
		text    string
		command string
	}{
		{"no offered command", nextaction.NextAction{Kind: "waiting", Label: "Waiting for review"}, "task_recover_waiting", core.StatusStepText, "conveyor task status t-9"},
		{"one offered command", nextaction.NextAction{Kind: "merge_approval", Label: "Merge approval", Choices: []nextaction.Choice{merge}}, "task_recover_merge_approval", "Take the step that the task offers.", "conveyor task merge t-9"},
		{"several offered commands", nextaction.NextAction{Kind: "merge_approval", Label: "Merge approval", Choices: []nextaction.Choice{merge, changes, merge}},
			"task_recover_merge_approval", "Choose one of the steps that the task offers: conveyor task merge t-9; conveyor task request-changes t-9 -f <feedback>.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := taskRecoverRefusal("t-9", tc.action)
			logRefusalRow(t, tc.name, refusal.Body())
			if refusal.Code != tc.code || refusal.Unchanged != "Conveyor did not change the task." || !strings.Contains(refusal.Message, tc.action.Label) {
				t.Fatalf("refusal = %+v", refusal)
			}
			if step := refusal.NextStep; step == nil || step.Actor != core.RefusalOperator || step.Text != tc.text || step.Command != tc.command {
				t.Fatalf("step = %+v", refusal.NextStep)
			}
			// The earlier text stays the cause, with every alternative.
			if refusal.Unwrap().Error() != taskRecoverRefusalMessage("t-9", tc.action) {
				t.Fatalf("cause = %v", refusal.Unwrap())
			}
		})
	}
}

// Each invalid recovery request keeps its 400 and names its own cause
// (req-refusal-next-step AC-1.3).
func TestRecoveryRequestRefusalCodes(t *testing.T) {
	for _, tc := range []struct {
		refusal *core.Refusal
		code    string
		command string
	}{
		{recoveryInvalidRequest(errors.New("decode")), recoveryInvalidRequestCode, ""},
		{recoveryInvalidDirection(errors.New("long")), recoveryInvalidDirectionCode, ""},
		{reviewRecoveryRequestIDMissing("t-9"), reviewRecoveryRequestIDMissingCode, "conveyor task recover t-9"},
		{recoveryVerificationRequired("t-9"), recoveryVerificationRequiredCode, "conveyor task recover t-9"},
		{recoveryVerificationUnexpected("t-9"), recoveryVerificationUnexpectedCode, "conveyor task recover t-9"},
		{reviewRecoveryRequestIDMissing(""), reviewRecoveryRequestIDMissingCode, ""},
	} {
		logRefusalRow(t, "recovery request "+tc.code+" "+tc.command, tc.refusal.Body())
		if tc.refusal.Code != tc.code || tc.refusal.NextStep == nil || tc.refusal.NextStep.Actor != core.RefusalOperator || tc.refusal.NextStep.Command != tc.command || tc.refusal.Unchanged != recoveryRequestUnchanged {
			t.Fatalf("%s refusal = %+v step=%+v", tc.code, tc.refusal, tc.refusal.NextStep)
		}
	}
	server, _ := failureClassesFixture(t)
	for _, tc := range []struct {
		path, body, code string
	}{
		{"/v1/tasks/failure-task/recover", `{`, recoveryInvalidRequestCode},
		{"/v1/work-orders/failure-order/recover", `{`, recoveryInvalidRequestCode},
		{"/v1/tasks/failure-task/review-round/recover", "", reviewRecoveryRequestIDMissingCode},
	} {
		response := failureRequest(t, server, http.MethodPost, tc.path, tc.body)
		if response.Code != http.StatusBadRequest || response.Header().Get(refusalErrorCodeHeader) != tc.code {
			t.Fatalf("%s status=%d body=%s", tc.path, response.Code, response.Body)
		}
	}
}

// Every cause of a workspace the caller may not see answers the same bytes
// and headers on REST and the same text on MCP, with no identifier, role, or
// existence signal (req-refusal-next-step AC-1.6; DEC-19).
func TestWorkspaceNotVisibleIsOneAnswer(t *testing.T) {
	direct := httptest.NewRecorder()
	writeWorkspaceNotFound(direct)
	tool := httptest.NewRecorder()
	writeWorkOrderToolError(tool, httptest.NewRequest(http.MethodPost, "/", nil), fmt.Errorf("no binding: %w", errWorkspaceNotVisible))
	if direct.Code != http.StatusNotFound || tool.Code != http.StatusNotFound || direct.Body.String() != tool.Body.String() || !reflect.DeepEqual(direct.Header(), tool.Header()) {
		t.Fatalf("direct %d %v %s, tool %d %v %s", direct.Code, direct.Header(), direct.Body, tool.Code, tool.Header(), tool.Body)
	}
	body, ok := core.ParseRefusalBody(direct.Body.Bytes())
	if !ok || body.Error != workspaceNotFoundCode || body.NextStep.Actor != core.RefusalOperator || body.NextStep.Command != "" || body.NextStep.Tool != "" {
		t.Fatalf("body = %s", direct.Body)
	}
	for _, err := range []error{errWorkspaceNotVisible, fmt.Errorf("capability missing: %w", errWorkspaceNotVisible), fmt.Errorf("authority missing: %w", errWorkspaceNotVisible)} {
		raw, _ := json.Marshal(mcpToolErrorResult("", "tool", err))
		want := `"text":"workspace_not_found: Conveyor cannot open this workspace. This request changed nothing. Next: The operator: Choose a workspace from your workspace list."`
		if !strings.Contains(string(raw), want) || strings.Contains(string(raw), "no binding") || strings.Contains(string(raw), "capability missing") {
			t.Fatalf("MCP answer %s", raw)
		}
	}
	if !errors.Is(fmt.Errorf("x: %w", errWorkspaceNotVisible), errWorkspaceNotVisible) || errors.Is(store.ErrNotFound, errWorkspaceNotVisible) {
		t.Fatal("the visibility sentinel check changed")
	}
}

// logRefusalRow logs one refusal table row as JSON, so a run with -v prints
// every row's code, message, unchanged text, and step for comparison across
// changes.
func logRefusalRow(t *testing.T, name string, body any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	t.Logf("REFUSAL-ROW %s %s", name, raw)
}
