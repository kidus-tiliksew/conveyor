package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestTaskLinkCommandRequiresAuditFieldsAndCallsREST(t *testing.T) {
	isolateConveyorEnv(t)
	previousWorkspace, previousWorkspaceExplicit := workspaceFlag, workspaceFlagExplicit
	workspaceFlag, workspaceFlagExplicit = "demo", false
	t.Cleanup(func() {
		workspaceFlag, workspaceFlagExplicit = previousWorkspace, previousWorkspaceExplicit
	})
	var body map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tasks/task-1/dependencies" || r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("X-Workspace-ID") != "demo" {
			t.Fatalf("request=%s %s auth=%q workspace=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Workspace-ID"))
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		_ = json.NewEncoder(w).Encode(store.DependencyAdditionResult{RequestID: body["request_id"], Added: true})
	}))
	defer server.Close()
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "token")
	command := addTaskDependencyCmd()
	var output strings.Builder
	command.SetOut(&output)
	command.SetArgs([]string{"task-1", "task-2", "--reason", "deliver first", "--request-id", "link-request"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if body["depends_on_task_id"] != "task-2" || body["reason"] != "deliver first" || body["request_id"] != "link-request" || !strings.Contains(output.String(), "task task-1 now depends on task-2") {
		t.Fatalf("body=%v output=%q", body, output.String())
	}

	noReason := addTaskDependencyCmd()
	var noReasonOut, noReasonErr strings.Builder
	noReason.SetOut(&noReasonOut)
	noReason.SetErr(&noReasonErr)
	noReason.SetArgs([]string{"task-1", "task-2"})
	if err := noReason.Execute(); err != nil {
		t.Fatalf("omitted reason and request-id error=%v", err)
	}
	if body["reason"] != "" || body["request_id"] == "" || !strings.Contains(noReasonErr.String(), "using request_id ") {
		t.Fatalf("body=%v stderr=%q", body, noReasonErr.String())
	}
}
