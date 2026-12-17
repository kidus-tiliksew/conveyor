package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOrderOpsMultiContextPaginationAndJoin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cursor := r.URL.Query().Get("cursor")
		switch r.URL.Path {
		case "/v1/work-orders/ord-1":
			_, _ = w.Write([]byte(`{"id":"ord-1","task_id":"task-1","state":"queued","stage":"verify"}`))
		case "/v1/tasks/task-1/verification":
			if cursor == "" {
				// Current context belongs to another order, plus page 1 has next_cursor.
				_, _ = w.Write([]byte(`{
					"current_context_id":"ctx-other",
					"contexts":{
						"items":[
							{"id":"ctx-other","metadata":{"work_order_id":"ord-other"}},
							{"id":"ctx-new","metadata":{"work_order_id":"ord-1"}}
						],
						"next_cursor":"page-2"
					}
				}`))
			} else {
				// Older context also belongs to ord-1 and holds an unresolved operation.
				_, _ = w.Write([]byte(`{
					"current_context_id":"ctx-other",
					"contexts":{
						"items":[{"id":"ctx-old","metadata":{"work_order_id":"ord-1"}}]
					}
				}`))
			}
		case "/v1/tasks/task-1/verification/contexts/ctx-new/operations":
			if cursor == "" {
				_, _ = w.Write([]byte(`{
					"items":[{"id":"op-new-1","context_id":"ctx-new","run_id":"run-new","state":"completed","metadata":{"step_id":"seed","target":"db"}}],
					"next_cursor":"op-p2"
				}`))
			} else {
				_, _ = w.Write([]byte(`{
					"items":[{"id":"op-new-2","context_id":"ctx-new","run_id":"run-new","state":"applied","metadata":{"step_id":"migrate","target":"db"}}]
				}`))
			}
		case "/v1/tasks/task-1/verification/contexts/ctx-new/attempts":
			_, _ = w.Write([]byte(`{
				"items":[{"id":"att-new","context_id":"ctx-new","run_id":"run-new","state":"completed","metadata":{"kind":"kit","kit_id":"smoke","exercise_id":"ex1"}}]
			}`))
		case "/v1/tasks/task-1/verification/contexts/ctx-old/operations":
			_, _ = w.Write([]byte(`{
				"items":[{"id":"op-old-1","context_id":"ctx-old","run_id":"run-old","state":"outcome_unknown","metadata":{"step_id":"deploy","target":"app"}}]
			}`))
		case "/v1/tasks/task-1/verification/contexts/ctx-old/attempts":
			_, _ = w.Write([]byte(`{
				"items":[{"id":"att-old","context_id":"ctx-old","run_id":"run-old","state":"outcome_unknown","metadata":{"kind":"kit","kit_id":"smoke","exercise_id":"ex2"}}]
			}`))
		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	}))
	defer srv.Close()

	c := &client{base: srv.URL, workspace: "demo"}

	var tableOut bytes.Buffer
	if err := runOrderOps(c, &tableOut, "ord-1", false); err != nil {
		t.Fatal(err)
	}
	table := tableOut.String()
	for _, want := range []string{"op-new-1", "op-new-2", "op-old-1", "kit:smoke:ex1", "kit:smoke:ex2", "outcome_unknown", "true"} {
		if !strings.Contains(table, want) {
			t.Fatalf("table output missing %q:\n%s", want, table)
		}
	}

	var jsonOut bytes.Buffer
	if err := runOrderOps(c, &jsonOut, "ord-1", true); err != nil {
		t.Fatal(err)
	}
	var rows []orderOpRow
	if err := json.Unmarshal(jsonOut.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3: %#v", len(rows), rows)
	}
	if rows[2].OperationID != "op-old-1" || rows[2].Subject != "kit:smoke:ex2" || !rows[2].Unresolved {
		t.Fatalf("unexpected older-context row: %#v", rows[2])
	}
}
