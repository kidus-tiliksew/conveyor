package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestTaskStaleCommands covers the stale filter of task list, the preview and
// request of task ack-stale, an older revision's refusal, and the refusal
// inside a work order session.
func TestTaskStaleCommands(t *testing.T) {
	change := core.StaleContextChange{Kind: core.StaleContextSystemDesign, ID: "design-a", PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}
	stale := core.StaleContext{Revision: "rev-1", Policy: core.StaleContextWarn, Changes: []core.StaleContextChange{change}}
	var acked []string
	refuse := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks":
			if r.URL.Query().Get("stale") != "true" {
				t.Errorf("list query = %s, want stale=true", r.URL.RawQuery)
			}
			w.Header().Set("X-Conveyor-Total", "1")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "task-a", "state": "queued", "repo": "app", "title": "Stale task", "stale_context": stale}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/task-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "task-a", "state": "queued", "stale_context": stale})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/task-a/ack-stale":
			body, _ := io.ReadAll(r.Body)
			acked = append(acked, string(body))
			if refuse {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"stale_context_revision_changed","message":"The stale context of task task-a changed after you read it."}`))
				return
			}
			_ = json.NewEncoder(w).Encode(core.StaleContextAcknowledgement{TaskID: "task-a", Changed: true, Cleared: []core.StaleContextChange{change}})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := &client{base: server.URL, token: "t"}

	var out, errOut bytes.Buffer
	if err := runTaskListFiltered(c, &out, &errOut, nil, true, 0, 0, false, false); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "CHANGES") || !strings.Contains(text, "task-a") || !strings.Contains(text, "  1  ") {
		t.Fatalf("stale list output:\n%s", text)
	}

	out.Reset()
	if err := runTaskAckStale(c, &out, "task-a", "", false); err != nil {
		t.Fatal(err)
	}
	if text := out.String(); !strings.Contains(text, "System Design design-a moved from version 1 to version 2.") || !strings.Contains(text, "Stale context is clear.") {
		t.Fatalf("ack output:\n%s", text)
	}
	if len(acked) != 1 || acked[0] != `{"revision":"rev-1"}` {
		t.Fatalf("ack bodies = %v", acked)
	}

	refuse = true
	if err := runTaskAckStale(c, io.Discard, "task-a", "rev-0", false); err == nil || !strings.Contains(err.Error(), "changed after you read it") {
		t.Fatalf("older revision = %v", err)
	}

	t.Setenv("CONVEYOR_WORK_ORDER_ID", "order-1")
	if err := runTaskAckStale(c, io.Discard, "task-a", "", false); err == nil || err.Error() != staleClaimText {
		t.Fatalf("ack inside a work order session = %v", err)
	}
	if len(acked) != 2 {
		t.Fatalf("a session ack reached the server: %v", acked)
	}
	if lines := staleSummaryLines("task-a", staleRead{StaleContext: &stale}); len(lines) != 3 || !strings.Contains(lines[2], "conveyor task ack-stale task-a") {
		t.Fatalf("show lines = %q", lines)
	}
}
