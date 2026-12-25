package postgres

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestAuditTailQueries keeps the bounds that make a repeated start cheap. The
// read of new events starts above the floor and asks for no payload, a start
// with nothing new names no event at all, and the counters are locked by the
// statement that reads them last and by no other.
func TestAuditTailQueries(t *testing.T) {
	for name, c := range map[string]struct {
		query         string
		wants, avoids []string
	}{
		"mark":          {lifecycleAuditMarkSQL, []string{"FROM lifecycle_audit_heads WHERE workspace_id=$1"}, []string{"events", "FOR UPDATE"}},
		"counters":      {lifecycleAuditCountersSQL, []string{"FROM workspace_activity_revisions WHERE workspace_id=$1"}, []string{"FROM events", "FOR UPDATE"}},
		"lock counters": {lifecycleAuditLockCountersSQL, []string{"FROM workspace_activity_revisions", "FOR UPDATE"}, []string{"FROM events"}},
		"keys":          {lifecycleAuditKeysSQL, []string{"workspace_id=$1", "id>$2", "id<=$3"}, []string{"payload_json", "ORDER BY"}},
		"touched":       {lifecycleAuditTouchSQL, []string{"workspace_id=$1", "generation=$2", "entity_digest=ANY($4)"}, []string{"events"}},
		"prior tasks":   {lifecycleAuditPriorTasksSQL, []string{"count(*)", "workspace_id=$1", "id<=$2", "kind=ANY($3)", "task_id=ANY($4)"}, []string{"payload_json", "EXISTS", "LIMIT"}},
		"prior orders":  {lifecycleAuditPriorOrdersSQL, []string{"count(*)", "workspace_id=$1", "id<=$2", "kind=ANY($3)", "job_id=ANY($4)"}, []string{"payload_json", "EXISTS", "LIMIT"}},
		"prefix":        {lifecycleAuditPrefixSQL, []string{"count(*)", "id<=$3", "(at,id)<=($4,$5)"}, []string{"payload_json"}},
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
	delta, args := lifecycleAuditHistoryStatement("ws", store.LifecycleAuditRange{After: 7, Through: 9, Corrections: true})
	if !strings.Contains(delta, "id>$3 AND id<=$4") || !strings.HasSuffix(delta, " ORDER BY at,id") || strings.Contains(delta, "(at,id)>") || len(args) != 4 || args[2] != int64(7) || args[3] != int64(9) {
		t.Errorf("read of new events=%q %v", delta, args)
	}
	if kinds := args[1].([]string); !slices.Contains(kinds, store.TaskHistoryCorrected) || len(kinds) != len(store.LifecycleAuditEventKinds())+1 {
		t.Errorf("kinds of new events=%v, want the audited kinds and the corrections", kinds)
	}
	rest, args := lifecycleAuditHistoryStatement("ws", store.LifecycleAuditRange{Through: 9, Cursor: store.LifecycleAuditCursor{At: at, ID: 3}})
	if !strings.HasSuffix(rest, " AND (at,id)>($5,$6) ORDER BY at,id") || len(args) != 6 || args[4] != at || args[5] != int64(3) {
		t.Errorf("read behind a cursor=%q %v", rest, args)
	}
	if kinds := args[1].([]string); slices.Contains(kinds, store.TaskHistoryCorrected) {
		t.Errorf("kinds of a full check=%v, want the audited kinds alone", kinds)
	}
}
