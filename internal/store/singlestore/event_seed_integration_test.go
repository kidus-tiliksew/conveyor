package singlestore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// singlestoreSeedEvents inserts test-only events with explicit AUTO_INCREMENT
// values far above existing IDs, reproducing the non-monotonic ranges that
// per-aggregator allocation produces in production.
func singlestoreSeedEvents(t *testing.T, st *Store, ctx context.Context, base int64, events []core.Event) []core.Event {
	t.Helper()
	ws, _ := store.WorkspaceFromContext(ctx)
	if base == 0 {
		if err := st.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0)+(1<<40) FROM events_columnstore`).Scan(&base); err != nil {
			t.Fatal(err)
		}
	}
	out := make([]core.Event, 0, len(events))
	for _, e := range events {
		if e.ID <= 0 || e.At.IsZero() {
			t.Fatalf("seed event needs a positive rank and a time: %+v", e)
		}
		e.ID = base + e.ID
		if e.Payload == nil {
			e.Payload = core.JSONPayload(struct{}{})
		}
		if e.ActorRole == "" {
			e.ActorID, e.ActorRole = "system", core.ActorSystem
		}
		e.At = e.At.UTC().Truncate(time.Microsecond)
		if _, err := st.db.ExecContext(ctx, `INSERT INTO events_columnstore (id,task_id,job_id,kind,actor_id,actor_role,payload_json,at,workspace_id,event_shard_key) VALUES (?,NULLIF(?,''),NULLIF(?,''),?,?,?,?,?,?,?)`, e.ID, e.TaskID, e.JobID, e.Kind, e.ActorID, string(e.ActorRole), string(e.Payload), e.At, ws, eventShardKey(e.TaskID)); err != nil {
			t.Fatal(err)
		}
		if e.TaskID != "" {
			if _, err := st.db.ExecContext(ctx, `UPDATE tasks SET last_event_at=?, last_event_id=? WHERE workspace_id=? AND id=? AND (last_event_id=0 OR ?>last_event_at OR (?=last_event_at AND ?>last_event_id))`, e.At, e.ID, ws, e.TaskID, e.At, e.At, e.ID); err != nil {
				t.Fatal(err)
			}

		}
		out = append(out, e)
	}
	return out
}

// SeedMergeJudgmentHistory appends one task-less workspace event through the
// normal writer, so a shared case can start from the judgment an earlier
// release stored. AppendEvent takes only task events.
func (s *Store) SeedMergeJudgmentHistory(ctx context.Context, event core.Event) error {
	return s.withTx(ctx, func(tx *sql.Tx) error { return insertWorkspaceEvent(ctx, tx, event) })
}
