package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTaskRecoverCLI(t *testing.T) {
	var gotPath, gotMethod, gotReqID, gotIdemp string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotReqID = r.Header.Get("X-Request-Id")
		gotIdemp = r.Header.Get("X-Idempotency-Key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"healthy","kind":"queued","task_id":"task-1","message":"Task is already queued and needs no recovery."}`))
	}))
	defer srv.Close()

	c := &client{base: srv.URL, token: "test-token", workspace: "demo"}
	var out, errOut bytes.Buffer
	if err := runTaskRecover(c, &out, &errOut, "task-1", "Check branch", "", nil, false); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/tasks/task-1/recover" {
		t.Fatalf("unexpected request: %s %s", gotMethod, gotPath)
	}
	if gotReqID == "" || gotReqID != gotIdemp || gotBody["request_id"] != gotReqID {
		t.Fatalf("request_id mismatch: header=%q idemp=%q body=%v", gotReqID, gotIdemp, gotBody["request_id"])
	}
	if !strings.Contains(errOut.String(), "request_id "+gotReqID) {
		t.Fatalf("expected generated request_id printed to stderr, got %q", errOut.String())
	}
	if !strings.Contains(out.String(), "Task is already queued and needs no recovery.") {
		t.Fatalf("unexpected stdout: %q", out.String())
	}
}

func TestTaskRecoverCLIDispositions(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/task-v/next-action":
			_, _ = w.Write([]byte(`{
				"kind":"verification_disposition",
				"current_order":{"id":"task-v-verify-1"},
				"details":{"dispositions":[
					{"context_id":"ctx-1","run_id":"run-1","operation_ids":["op-1"],"input_digest":"dig-1","subject":"kit:smoke:e1","state":"outcome_unknown"}
				]}
			}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/task-v/recover":
			if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"id":"task-v-verify-1","state":"queued"}`))
		default:
			t.Fatalf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()

	c := &client{base: srv.URL, token: "test-token", workspace: "demo"}
	var out, errOut bytes.Buffer
	disp := &orderRecoverDisposition{Default: "applied", Reason: "verified manually"}
	if err := runTaskRecover(c, &out, &errOut, "task-v", "", "req-fixed", disp, false); err != nil {
		t.Fatal(err)
	}
	if posted["request_id"] != "req-fixed" || posted["verification"] == nil {
		t.Fatalf("unexpected posted payload: %#v", posted)
	}
	if !strings.Contains(out.String(), "run run-1: applied (kit:smoke:e1)") {
		t.Fatalf("unexpected stdout: %q", out.String())
	}
}

func TestTaskRedispatchCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tasks/task-r/redispatch" {
			t.Fatalf("unexpected call: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"task-r","state":"queued","next_stage":"implement"}`))
	}))
	defer srv.Close()

	c := &client{base: srv.URL, token: "test-token", workspace: "demo"}
	var out bytes.Buffer
	if err := runTaskRedispatch(c, &out, "task-r", false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "redispatched task task-r (state queued, next stage implement)") {
		t.Fatalf("unexpected stdout: %q", out.String())
	}
}

func TestTaskStatusNoOrderRedispatchHint(t *testing.T) {
	action := nextActionView{
		Choices: []nextActionChoice{
			{ID: "recover", Path: "/v1/tasks/task-parked/redispatch"},
		},
	}
	cmd, ok := choiceCommand("task-parked", action, action.Choices[0])
	if !ok || cmd != "conveyor task redispatch task-parked" {
		t.Fatalf("got (%q, %v), want (%q, true)", cmd, ok, "conveyor task redispatch task-parked")
	}
}

func TestTaskStatusAdjudicateFindingsHint(t *testing.T) {
	action := nextActionView{
		Choices: []nextActionChoice{
			{ID: "adjudicate_findings", Path: "/v1/tasks/task-disputed/adjudicate-findings"},
		},
	}
	cmd, ok := choiceCommand("task-disputed", action, action.Choices[0])
	want := `conveyor task adjudicate task-disputed --finding <id> --resolution <upheld|overruled|wont_fix> --rationale "<rationale>"`
	if !ok || cmd != want {
		t.Fatalf("got (%q, %v), want (%q, true)", cmd, ok, want)
	}
}
