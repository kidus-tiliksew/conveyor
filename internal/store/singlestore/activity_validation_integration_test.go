//go:build integration

package singlestore

import (
	"context"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestActivityValidationEventCountersAndPlanCardinality(t *testing.T) {
	st := openOwnedStore(t)
	ctx := store.WithWorkspace(context.Background(), "ws-av-test")
	if _, err := st.CreateWorkspace(ctx, "ws-av-test", "ws-av-test", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.CreateTask(ctx, core.Task{
		ID:        "task-av-1",
		Workspace: "ws-av-test",
		Repo:      "repo",
		Branch:    "main",
		Title:     "av test",
		State:     core.TaskQueued,
	}); err != nil {
		t.Fatal(err)
	}

	var wantCount, wantMaxID int64
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(id), 0) FROM events_columnstore WHERE workspace_id=?`, "ws-av-test").Scan(&wantCount, &wantMaxID); err != nil {
		t.Fatal(err)
	}

	got, err := st.ReadActivityValidation(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.EventCount != wantCount || got.EventMaxID != wantMaxID {
		t.Fatalf("ReadActivityValidation = (%d, %d), want (%d, %d)", got.EventCount, got.EventMaxID, wantCount, wantMaxID)
	}

	// Verify distinct microsecond timestamps compile at most 1 plan in PLANCACHE.
	for i := range 3 {
		if _, err := st.ReadActivityValidation(ctx, now.Add(time.Duration(i+1)*time.Microsecond)); err != nil {
			t.Fatal(err)
		}
	}
	var plans int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.PLANCACHE WHERE QUERY_TEXT LIKE '%workspace_activity_revisions%' AND QUERY_TEXT LIKE '%now_ts%'`).Scan(&plans); err != nil {
		t.Fatal(err)
	}
	if plans > 1 {
		t.Fatalf("expected <= 1 cached plan for ReadActivityValidation, got %d", plans)
	}
}
