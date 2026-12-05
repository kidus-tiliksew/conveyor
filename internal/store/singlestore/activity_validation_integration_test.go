package singlestore

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestActivityValidationEventCountersAndPlanCardinality(t *testing.T) {
	st := openOwnedStore(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws-av-test")
	if _, err := st.CreateWorkspace(ctx, "ws-av-test", "ws-av-test", &config.Config{Workspace: "ws-av-test"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := st.CreateTask(ctx, core.Task{
		ID:         "task-av-1",
		Workspace:  "ws-av-test",
		Repo:       "repo",
		BaseBranch: "main",
		Branch:     "conveyor/task-av-1",
		Title:      "av test",
		State:      core.TaskQueued,
		CreatedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{
		ID:     "task-av-1-implement",
		TaskID: "task-av-1",
		Stage:  core.StageImplement,
		State:  core.JobPending,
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

	// Verify distinct microsecond timestamps compile exactly 1 plan in PLANCACHE.
	for i := range 3 {
		if _, err := st.ReadActivityValidation(ctx, now.Add(time.Duration(i+1)*time.Microsecond)); err != nil {
			t.Fatal(err)
		}
	}
	var plans int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.PLANCACHE WHERE QUERY_TEXT LIKE '%workspace_activity_revisions%' AND QUERY_TEXT LIKE '%now_ts%'`).Scan(&plans); err != nil {
		t.Fatal(err)
	}
	if plans != 1 {
		t.Fatalf("expected 1 cached plan for ReadActivityValidation, got %d", plans)
	}
}

func TestMarkerLatestSummariesPlanHasNoResultTable(t *testing.T) {
	st := openOwnedStore(t)
	query, args := markerLatestSummariesQuery("ws-av-test", []string{"task-av-1"})
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if len(plan) == 0 {
		t.Fatal("missing query plan")
	}
	if strings.Contains(joined, "CREATE RESULT TABLE") || strings.Contains(joined, "events_columnstore") {
		t.Fatalf("latest-summary plan scans events or builds a result table:\n%s", joined)
	}
}

func TestListActivityMarkersRevisionCache(t *testing.T) {
	st := openOwnedStore(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "ws-marker-cache")
	if _, err := st.CreateWorkspace(ctx, "ws-marker-cache", "ws-marker-cache", &config.Config{Workspace: "ws-marker-cache"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.CreateTask(ctx, core.Task{
		ID: "task-marker-cache", Workspace: "ws-marker-cache", Repo: "repo", BaseBranch: "main",
		Branch: "conveyor/task-marker-cache", Title: "cache", State: core.TaskQueued, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListActivityMarkers(ctx); err != nil {
		t.Fatal(err)
	}
	var statements atomic.Int64
	counted := withBackendStatementCounter(ctx, &statements)
	if _, err := st.ListActivityMarkers(counted); err != nil {
		t.Fatal(err)
	}
	if statements.Load() != 0 {
		t.Fatalf("second full-workspace ListActivityMarkers issued %d statements", statements.Load())
	}
	reads := st.markerListReads.Load()
	if err := st.CreateJob(ctx, core.Job{ID: "task-marker-cache-implement", TaskID: "task-marker-cache", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	markers, err := st.ListActivityMarkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.markerListReads.Load() == reads {
		t.Fatal("changed revision reused the marker cache")
	}
	if len(markers) != 1 || markers[0].LatestStage != core.StageImplement {
		t.Fatalf("after job markers=%+v", markers)
	}
}

func TestListActivityMarkersPeerCheckDropsStaleCache(t *testing.T) {
	writer := openOwnedStore(t)
	reader, err := Open(t.Context(), sharedDatabase.cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	ws := "ws-peer-marker"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := writer.CreateWorkspace(ctx, ws, ws, &config.Config{Workspace: ws}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	taskID := "task-peer-marker"
	if err := writer.CreateTask(ctx, core.Task{
		ID: taskID, Workspace: ws, Repo: "repo", BaseBranch: "main",
		Branch: "conveyor/task-peer-marker", Title: "peer", State: core.TaskQueued, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	warmed, err := reader.ListActivityMarkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reader.markerMu.Lock()
	entry, cached := reader.markerCache[ws]
	reader.markerMu.Unlock()
	if !cached || !entry.horizon.IsZero() {
		t.Fatalf("warm cache=%t horizon=%s", cached, entry.horizon)
	}
	var statements atomic.Int64
	counted := withBackendStatementCounter(ctx, &statements)
	if _, err := reader.ListActivityMarkers(counted); err != nil {
		t.Fatal(err)
	}
	if statements.Load() != 0 {
		t.Fatalf("unchanged full-workspace read issued %d statements", statements.Load())
	}
	if err := writer.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "peer.marker"}); err != nil {
		t.Fatal(err)
	}
	stale, err := reader.ListActivityMarkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if markerLastEventID(stale, taskID) != markerLastEventID(warmed, taskID) {
		t.Fatal("full-workspace read refreshed before the peer check accepted the write")
	}
	if _, err := reader.PeerMarks(context.Background()); err != nil {
		t.Fatal(err)
	}
	full, err := reader.ListActivityMarkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := reader.ListActivityMarkersForTasks(ctx, []string{taskID})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := markerLastEventID(full, taskID), markerLastEventID(scoped, taskID); got != want || got == markerLastEventID(warmed, taskID) {
		t.Fatalf("after peer accept full=%d scoped=%d warmed=%d", got, want, markerLastEventID(warmed, taskID))
	}
}

func markerLastEventID(markers []store.ActivityMarker, taskID string) int64 {
	for _, marker := range markers {
		if marker.TaskID == taskID {
			return marker.LastEventID
		}
	}
	return -1
}
