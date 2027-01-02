package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestTaskEditSendsOnlyTheNamedFields(t *testing.T) {
	bodyPath := writeTaskPlanFile(t, "Body from a file.\n")
	for name, tc := range map[string]struct {
		stdin string
		args  []string
		want  map[string]any
	}{
		"title with the default reason": {"", []string{"--title", "New title"}, map[string]any{"title": "New title", "reason": defaultTaskEditReason}},
		"body from a file":              {"", []string{"--body-file", bodyPath, "-r", "typo"}, map[string]any{"body": "Body from a file.\n", "reason": "typo"}},
		"body from stdin":               {"Piped body", []string{"--body-file", "-"}, map[string]any{"body": "Piped body"}},
		"repository and base":           {"", []string{"--repo", "website", "--base", "release", "--request-id", "edit-1"}, map[string]any{"repo": "website", "base_branch": "release", "request_id": "edit-1"}},
		"replacement links":             {"", []string{"--requirement", "req-a", "--requirement", "req-b", "--design", "design-a"}, map[string]any{"requirement_ids": []any{"req-a", "req-b"}, "system_design_ids": []any{"design-a"}}},
		"added and removed links":       {"", []string{"--add-requirement", "req-a", "--remove-requirement", "req-b", "--remove-design", "design-a"}, map[string]any{"add_requirement_ids": []any{"req-a"}, "remove_requirement_ids": []any{"req-b"}, "remove_system_design_ids": []any{"design-a"}}},
	} {
		t.Run(name, func(t *testing.T) {
			capture := planCaptureServer(t, http.StatusOK, map[string]any{"request_id": "edit-1", "changes": map[string]any{"title": map[string]any{"old": "a", "new": "b"}}})
			output, err := runTaskRoot(t, tc.stdin, append([]string{"task", "edit", "task-1"}, tc.args...)...)
			if err != nil {
				t.Fatalf("edit: %v\n%s", err, output)
			}
			requests := capture.all()
			if len(requests) != 1 || requests[0].Method != http.MethodPatch || requests[0].Path != "/v1/tasks/task-1" {
				t.Fatalf("requests = %+v", requests)
			}
			body := requests[0].Body
			for key, want := range tc.want {
				if got := body[key]; !equalJSONValue(got, want) {
					t.Fatalf("%s = %#v, want %#v (body %#v)", key, got, want, body)
				}
			}
			allowed := []string{"request_id", "reason"}
			for key := range tc.want {
				allowed = append(allowed, key)
			}
			for key := range body {
				if !slices.Contains(allowed, key) {
					t.Fatalf("body sends unset field %s: %#v", key, body)
				}
			}
			if id, _ := body["request_id"].(string); id == "" {
				t.Fatalf("body has no request_id: %#v", body)
			}
			if !strings.Contains(output, "edited task task-1: title (request edit-1)") {
				t.Fatalf("output = %q", output)
			}
		})
	}
}

func TestTaskEditRefusesBeforeAnyRequest(t *testing.T) {
	for name, args := range map[string][]string{
		"no field":             {"task", "edit", "task-1"},
		"only a reason":        {"task", "edit", "task-1", "--reason", "why"},
		"blank reason":         {"task", "edit", "task-1", "--title", "x", "--reason", " "},
		"body and body file":   {"task", "edit", "task-1", "--body", "x", "--body-file", "-"},
		"list and addition":    {"task", "edit", "task-1", "--requirement", "a", "--add-requirement", "b"},
		"design and removal":   {"task", "edit", "task-1", "--design", "a", "--remove-design", "b"},
		"missing body file":    {"task", "edit", "task-1", "--body-file", "/nonexistent/body.md"},
		"two task identifiers": {"task", "edit", "task-1", "task-2", "--title", "x"},
	} {
		t.Run(name, func(t *testing.T) {
			capture := planCaptureServer(t, http.StatusOK, map[string]any{})
			if _, err := runTaskRoot(t, "", args...); err == nil {
				t.Fatal("command accepted a refused input")
			}
			if requests := capture.all(); len(requests) != 0 {
				t.Fatalf("requests = %+v, want none", requests)
			}
		})
	}
	capture := planCaptureServer(t, http.StatusConflict, map[string]string{"error": "work_started", "message": "task task-1 cannot be edited because its implement work order task-1-implement-1 has been claimed. Nothing changed."})
	output, err := runTaskRoot(t, "", "task", "edit", "task-1", "--title", "Late")
	if err == nil || !strings.Contains(err.Error()+output, "work_started") {
		t.Fatalf("server refusal err = %v output = %q", err, output)
	}
	if requests := capture.all(); len(requests) != 1 {
		t.Fatalf("requests = %+v", requests)
	}
}

func equalJSONValue(got, want any) bool {
	switch typed := want.(type) {
	case []any:
		values, ok := got.([]any)
		return ok && slices.Equal(values, typed)
	default:
		return got == want
	}
}
