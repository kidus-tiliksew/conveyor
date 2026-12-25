package singlestore

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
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

// TestAuditTailQueries keeps the bounds that make a repeated start cheap. The
// read of new events starts above the floor and asks for no payload, a start
// with nothing new names no event at all, and the full check has one order and
// one set of kinds.
func TestAuditTailQueries(t *testing.T) {
	for name, c := range map[string]struct {
		query         string
		wants, avoids []string
	}{
		"mark":          {lifecycleAuditMarkSQL, []string{"FROM lifecycle_audit_heads WHERE workspace_id=?", "FOR UPDATE"}, []string{"events"}},
		"counters":      {lifecycleAuditCountersSQL, []string{"workspace_activity_revisions", "task_event_positions"}, []string{"events_columnstore", "FOR UPDATE"}},
		"lock position": {lifecycleAuditLockPositionSQL, []string{"task_event_positions", "FOR UPDATE"}, []string{"events_columnstore"}},
		"lock counters": {lifecycleAuditLockCountersSQL, []string{"workspace_activity_revisions", "FOR UPDATE"}, []string{"events_columnstore"}},
		"keys":          {lifecycleAuditKeysSQL, []string{"workspace_id=?", "id>?", "id<=?"}, []string{"payload_json", "ORDER BY"}},
		"witnesses":     {lifecycleAuditWitnessesSQL, []string{"w.workspace_id=? AND w.position>? AND w.position<=?"}, []string{"events_columnstore"}},
		"visible":       {lifecycleAuditVisibleSQL, []string{"FORCE INDEX (events_task_event_idx)", "e.event_shard_key=w.event_shard_key", "w.position>? AND w.position<=?"}, []string{"payload_json", "LEFT JOIN"}},
		"touched":       {lifecycleAuditTouchSQL, []string{"workspace_id=?", "generation=?", "entity_digest IN ("}, []string{"events"}},
	} {
		for _, want := range c.wants {
			if !strings.Contains(c.query, want) {
				t.Errorf("%s: %q misses %q", name, c.query, want)
			}
		}
		for _, avoid := range c.avoids {
			if strings.Contains(c.query, avoid) {
				t.Errorf("%s: %q holds %q", name, c.query, avoid)
			}
		}
	}

	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	kinds := len(store.LifecycleAuditEventKinds())
	delta, args := lifecycleAuditHistoryStatement("ws", store.LifecycleAuditRange{After: 7, Through: 9, Corrections: true})
	if !strings.Contains(delta, "id>? AND id<=?") || !strings.HasSuffix(delta, ") ORDER BY at,id") || strings.Contains(delta, "at>?") ||
		len(args) != 3+kinds+1 || strings.Count(delta, "?") != len(args) || args[1] != int64(7) || args[2] != int64(9) || args[len(args)-1] != store.TaskHistoryCorrected {
		t.Errorf("read of new events=%q %v", delta, args)
	}
	rest, args := lifecycleAuditHistoryStatement("ws", store.LifecycleAuditRange{Through: 9, Cursor: store.LifecycleAuditCursor{At: at, ID: 3}})
	if !strings.HasSuffix(rest, " AND (at>? OR (at=? AND id>?)) ORDER BY at,id") || len(args) != 3+kinds+3 || strings.Count(rest, "?") != len(args) || args[len(args)-3] != at || args[len(args)-1] != int64(3) {
		t.Errorf("read behind a cursor=%q %v", rest, args)
	}

	// The question about earlier events names the entities, their kinds and the
	// floor, and it widens in the fixed buckets.
	for space, column := range map[core.LifecycleSpace]string{core.TaskLifecycle: " AND task_id IN (", core.WorkOrderLifecycle: " AND job_id IN ("} {
		own := store.LifecycleAuditSpaceKinds(space)
		prior, args := lifecycleAuditPriorStatement("ws", 9, space, []string{"a", "b"})
		if !strings.HasPrefix(prior, "SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND id<=? AND kind IN (") || !strings.HasSuffix(prior, column+"?,?,?,?)") ||
			strings.Contains(prior, "payload_json") || len(args) != 2+len(own)+4 || strings.Count(prior, "?") != len(args) || args[1] != int64(9) || args[2] != own[0] || args[2+len(own)] != "a" {
			t.Errorf("earlier events of a %s=%q %v", space, prior, args)
		}
	}
}
