package singlestore

import (
	"strings"
	"testing"
)

func TestEventPageRevisionSQLSkipsEventsColumnstore(t *testing.T) {
	// case: EVT-004
	if strings.Contains(eventPageRevisionSQL, "events_columnstore") {
		t.Fatalf("EventPageRevision must not query events_columnstore: %s", eventPageRevisionSQL)
	}
	if !strings.Contains(eventPageRevisionSQL, "workspace_activity_revisions") {
		t.Fatalf("EventPageRevision must read workspace_activity_revisions: %s", eventPageRevisionSQL)
	}
}

func TestCompactHistorySQLChargesStoredPayloadLength(t *testing.T) {
	if !strings.Contains(taskEventWindowSelect, "LENGTH(payload_json)") {
		t.Fatal("compact history must charge stored LENGTH(payload_json)")
	}
	if !strings.Contains(taskEventWindowSelect, "%[6]s") {
		t.Fatal("compact history must project the returned payload separately")
	}
}
