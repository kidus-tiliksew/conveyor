package singlestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestLifecycleCorrectionClaimIntegration: a run that does not see a committed
// correction waits for exactly that event through the correction's claim row.
// It writes no duplicate once the event shows, and when the event never shows
// it ends as retryable and rolls back what it wrote.
func TestLifecycleCorrectionClaimIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, task := seedClaimTask(t, st, "correction-claim")
	ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
	badEdge := func(rank int64) core.Event {
		return core.Event{ID: rank, TaskID: task.ID, Kind: "task.state_changed", At: time.Now().UTC().Add(time.Duration(rank) * time.Microsecond),
			Payload: core.JSONPayload(map[string]any{"from": core.TaskClaiming, "to": core.TaskClaiming})}
	}
	corrections := func() []int64 {
		t.Helper()
		rows, err := st.db.QueryContext(ctx, `SELECT id FROM events_columnstore WHERE workspace_id=? AND kind=? ORDER BY id`, ws, store.TaskHistoryCorrected)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	// Each bad event records a wrong source and an absent edge.
	singlestoreSeedEvents(t, st, ctx, 0, []core.Event{badEdge(1)})
	if written, err := st.RecordLifecycleHistoryCorrections(ctx); err != nil || written != 2 {
		t.Fatalf("written=%d err=%v, want 2", written, err)
	}
	stored := corrections()
	if len(stored) != 2 {
		t.Fatalf("corrections=%v, want 2", stored)
	}

	hidden := hideEvent(t, st, ws, stored[1])
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		written int
		err     error
	}
	done := make(chan outcome, 1)
	go func(ctx context.Context) {
		written, err := st.RecordLifecycleHistoryCorrections(ctx)
		done <- outcome{written, err}
	}(waitCtx)
	awaitClaimWait(t, obs)
	select {
	case got := <-done:
		t.Fatalf("the run ended before the claimed correction was visible: %+v", got)
	default:
	}
	hidden.restore(t, st)
	if got := <-done; got.err != nil || got.written != 0 {
		t.Fatalf("after the correction showed, the run returned %+v, want 0 written", got)
	}
	if got := corrections(); len(got) != 2 || got[0] != stored[0] || got[1] != stored[1] {
		t.Fatalf("corrections=%v, want %v", got, stored)
	}

	// A new violation sorts before the hidden one, so the run has already
	// written its corrections when the wait gives up.
	shortClaimWait(t)
	hidden = hideEvent(t, st, ws, stored[1])
	earlier := badEdge(1)
	earlier.At = earlier.At.Add(-time.Hour)
	singlestoreSeedEvents(t, st, ctx, 0, []core.Event{earlier})
	waitCtx, obs = observeClaimedRecordWait(ctx)
	if written, err := st.RecordLifecycleHistoryCorrections(waitCtx); written != 0 || !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("written=%d err=%v, want ErrRetryable", written, err)
	}
	awaitClaimWait(t, obs)
	if got := corrections(); len(got) != 1 || got[0] != stored[0] {
		t.Fatalf("a run that gave up left corrections %v, want only %d", got, stored[0])
	}
	hidden.restore(t, st)
	written, err := st.RecordLifecycleHistoryCorrections(ctx)
	if err != nil || written == 0 {
		t.Fatalf("written=%d err=%v, want the earlier event's corrections", written, err)
	}
	if got := corrections(); len(got) != 2+written {
		t.Fatalf("corrections=%v, want %d", got, 2+written)
	}
}
