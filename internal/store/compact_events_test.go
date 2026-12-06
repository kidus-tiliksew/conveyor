package store

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestCompactEventPayload(t *testing.T) {
	decode := func(t *testing.T, payload json.RawMessage) map[string]any {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatalf("decode %s: %v", payload, err)
		}
		return fields
	}
	t.Run("removes both top-level snapshot keys from work-order objects", func(t *testing.T) {
		stored := json.RawMessage(`{"id":"wo-1","attempt_id":"a1","governance_snapshot":{"designs":[{"content":"body"}]},"served_requirement_snapshot":[{"id":"req"}],"nested":{"governance_snapshot":"kept"}}`)
		got := decode(t, CompactEventPayload("work_order.claimed", stored))
		want := map[string]any{"id": "wo-1", "attempt_id": "a1", "nested": map[string]any{"governance_snapshot": "kept"}}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("compact payload=%v, want %v", got, want)
		}
	})
	t.Run("removes one present key", func(t *testing.T) {
		got := decode(t, CompactEventPayload("work_order.updated", json.RawMessage(`{"id":"wo-1","served_requirement_snapshot":[]}`)))
		if !reflect.DeepEqual(got, map[string]any{"id": "wo-1"}) {
			t.Fatalf("compact payload=%v", got)
		}
	})
	for name, tc := range map[string]struct {
		kind    string
		payload string
	}{
		"object without either key":          {"work_order.claimed", `{"id":"wo-1", "progress":"spaced"}`},
		"another kind":                       {"review.completed", `{"governance_snapshot":"kept","verdict":"approve"}`},
		"array payload":                      {"work_order.updated", `[1,"governance_snapshot"]`},
		"scalar payload":                     {"work_order.updated", `"governance_snapshot"`},
		"malformed payload":                  {"work_order.updated", `{"governance_snapshot":`},
		"empty payload":                      {"work_order.updated", ``},
		"kind sharing only part of a prefix": {"work_order", `{"governance_snapshot":"kept"}`},
	} {
		t.Run(name+" keeps the stored bytes", func(t *testing.T) {
			stored := json.RawMessage(tc.payload)
			if got := CompactEventPayload(tc.kind, stored); !bytes.Equal(got, stored) {
				t.Fatalf("CompactEventPayload(%q, %s)=%s, want the stored bytes", tc.kind, stored, got)
			}
		})
	}
}

func TestCompactTaskEventWindowOmitsSnapshotsAndMarksAudit(t *testing.T) {
	// case: EVT-007
	onlySnapshots := json.RawMessage(`{"governance_snapshot":{"a":1},"served_requirement_snapshot":{"b":2}}`)
	window := TaskEventWindow{Events: []core.Event{
		{ID: 1, Kind: "work_order.claimed", Payload: json.RawMessage(`{"id":"wo-1","governance_snapshot":{"a":1},"served_requirement_snapshot":[]}`)},
		{ID: 2, Kind: "work_order.updated", Payload: onlySnapshots},
		{ID: 3, Kind: "review.completed", Payload: json.RawMessage(`{"governance_snapshot":"kept"}`)},
	}}
	full := CompactTaskEventWindow(TaskEventWindowQuery{}, window)
	if string(full.Events[0].Payload) != string(window.Events[0].Payload) || full.AuditKeysOmitted != nil {
		t.Fatalf("default window compacted: %+v", full)
	}
	got := CompactTaskEventWindow(TaskEventWindowQuery{Compact: true}, window)
	if bytes.Contains(got.Events[0].Payload, []byte("governance_snapshot")) || bytes.Contains(got.Events[0].Payload, []byte("served_requirement_snapshot")) {
		t.Fatalf("compact payload=%s", got.Events[0].Payload)
	}
	if !got.AuditKeysOmitted[1] || !got.AuditKeysOmitted[2] {
		t.Fatalf("audit omitted=%v", got.AuditKeysOmitted)
	}
	if string(got.Events[2].Payload) != `{"governance_snapshot":"kept"}` || got.AuditKeysOmitted[3] {
		t.Fatalf("other kind payload=%s omitted=%v", got.Events[2].Payload, got.AuditKeysOmitted)
	}
	var empty map[string]any
	if err := json.Unmarshal(got.Events[1].Payload, &empty); err != nil || len(empty) != 0 {
		t.Fatalf("snapshot-only payload=%s", got.Events[1].Payload)
	}
}
