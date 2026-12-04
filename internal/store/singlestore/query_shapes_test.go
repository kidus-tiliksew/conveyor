package singlestore

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestActivityValidationSQLShapeAndNoEventsScan(t *testing.T) {
	schema := &activityValidationSchema{
		deadlines: []string{"`lease_expires_at`", "`queue_deadline`", "`execution_deadline`"},
	}
	t1 := time.Date(2026, 12, 4, 6, 0, 0, 123000, time.UTC)
	t2 := time.Date(2026, 12, 4, 6, 0, 0, 456000, time.UTC)
	q1, a1 := activityValidationSQL(schema, "ws-1", t1)
	q2, a2 := activityValidationSQL(schema, "ws-1", t2)
	if q1 != q2 {
		t.Fatalf("expected constant SQL across timestamps:\n%s\nvs\n%s", q1, q2)
	}
	if strings.Contains(q1, "events_columnstore") {
		t.Fatalf("activityValidationSQL must not scan events_columnstore: %s", q1)
	}
	if !strings.Contains(q1, "CROSS JOIN (SELECT ? AS now_ts) t") {
		t.Fatalf("expected single now_ts binding in %s", q1)
	}
	if len(a1) != 5 || len(a2) != 5 {
		t.Fatalf("expected 5 args, got %d and %d", len(a1), len(a2))
	}
}

func TestPaddedBucketSizes(t *testing.T) {
	for _, tc := range []struct {
		n, want int
	}{
		{0, 0}, {1, 1}, {2, 4}, {4, 4}, {5, 16}, {16, 16}, {17, 64}, {65, 128}, {129, 256}, {300, 300},
	} {
		if got := paddedBucketSize(tc.n); got != tc.want {
			t.Fatalf("paddedBucketSize(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
	padded := padStrings([]string{"a", "b"})
	if len(padded) != 4 || padded[0] != "a" || padded[1] != "b" || padded[2] != "a" || padded[3] != "a" {
		t.Fatalf("unexpected padStrings output: %v", padded)
	}
}

func TestMarkerQueriesIncludeEventShardKey(t *testing.T) {
	q, _ := markerFoldQuery(store.MarkerFoldInput{Workspace: "ws", Page: []string{"t1"}})
	if !strings.Contains(q, "e.event_shard_key=e.task_id") {
		t.Fatalf("markerFoldQuery missing event_shard_key: %s", q)
	}
	q, _ = markerSubmissionQuery("ws", []string{"t1"})
	if !strings.Contains(q, "e.event_shard_key=e.task_id") {
		t.Fatalf("markerSubmissionQuery missing event_shard_key: %s", q)
	}
	q, _ = markerRequestClaimQuery("ws", []markerClaimNeed{{taskID: "t1", since: time.Now()}})
	if !strings.Contains(q, "e.event_shard_key=e.task_id") {
		t.Fatalf("markerRequestClaimQuery missing event_shard_key: %s", q)
	}
	q, _ = markerLifecycleQuery(store.MarkerFoldInput{Workspace: "ws", LiveReviewTasks: []string{"t1"}}, []string{"j1"})
	if !strings.Contains(q, "e.event_shard_key=e.task_id") {
		t.Fatalf("markerLifecycleQuery missing event_shard_key: %s", q)
	}
}

func TestRemainingDynamicINCallersArePadded(t *testing.T) {
	if got := verificationMarks(3); got != "?,?,?,?" {
		t.Fatalf("verificationMarks(3) = %q, want 4 placeholders", got)
	}
	q, args := requirementDeliveryEventsStatement("ws", []string{"t1", "t2"})
	if strings.Count(q, "?") != 10 || len(args) != 10 {
		t.Fatalf("requirementDeliveryEventsStatement(2) = (%d ?, %d args), want (10, 10)", strings.Count(q, "?"), len(args))
	}
	s := &Store{}
	pred, predArgs := s.taskStatePredicate("state", []string{"queued", "running"}, false)
	if strings.Count(pred, "?") != 4 || len(predArgs) != 4 {
		t.Fatalf("taskStatePredicate(2) = (%q, %d args), want 4 placeholders", pred, len(predArgs))
	}
}
