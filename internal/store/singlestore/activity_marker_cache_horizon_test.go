package singlestore

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestActivityMarkerCacheRejectsReviewLeaseHorizon(t *testing.T) {
	st := &Store{}
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	markers := []store.ActivityMarker{{TaskID: "task-1"}}
	st.storeActivityMarkers("ws", 7, now.Add(time.Minute), markers)
	if got, ok := st.cachedActivityMarkers("ws", 7, now); !ok || len(got) != 1 {
		t.Fatalf("before horizon hit=%t markers=%v", ok, got)
	}
	if _, ok := st.cachedActivityMarkers("ws", 7, now.Add(time.Minute)); ok {
		t.Fatal("cache hit at the review lease horizon")
	}
	if _, ok := st.cachedActivityMarkers("ws", 7, now.Add(2*time.Minute)); ok {
		t.Fatal("cache hit after the review lease horizon")
	}
	if _, ok := st.cachedActivityMarkers("ws", 8, now); ok {
		t.Fatal("changed revision reused the marker cache")
	}
	st.storeActivityMarkers("ws", 7, time.Time{}, markers)
	if _, ok := st.cachedActivityMarkers("ws", 7, now.Add(24*time.Hour)); !ok {
		t.Fatal("a zero horizon expired the cache")
	}
}

func TestActivityMarkerCacheHorizonIncludesImplementLeaseAndExecutionDeadline(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	lease := now.Add(time.Minute)
	rows := []markerRow{{taskID: "task-1", state: core.TaskRunning}}
	orders := map[string][]core.WorkOrder{"task-1": {{
		ID: "impl-1", TaskID: "task-1", Stage: core.StageImplement, State: core.WorkOrderClaimed,
		ClaimantID: "user:ada", LeaseExpiresAt: lease,
	}}}
	got := activityMarkerCacheHorizon(rows, orders, nil, now, time.Time{})
	if !got.Equal(lease) {
		t.Fatalf("implement lease horizon = %s, want %s", got, lease)
	}
	deadline := now.Add(30 * time.Second)
	orders["task-1"][0].RetrySuppressed = true
	orders["task-1"][0].ExecutionDeadline = deadline
	orders["task-1"][0].LeaseExpiresAt = now.Add(2 * time.Hour)
	got = activityMarkerCacheHorizon(rows, orders, nil, now, time.Time{})
	if !got.Equal(deadline) {
		t.Fatalf("execution deadline horizon = %s, want %s", got, deadline)
	}
}

func TestActivityMarkerCacheWaitsForVisibleTaskEvent(t *testing.T) {
	st := &Store{}
	hidden := true
	hook := func(string) (bool, error) { return !hidden, nil }
	markerVisibilityHook.Store(&hook)
	t.Cleanup(func() { markerVisibilityHook.Store(nil) })
	stale := []store.ActivityMarker{{TaskID: "task-1", LastEventID: 10}}
	if err := st.cacheActivityMarkers(t.Context(), "ws", 3, time.Time{}, stale); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.cachedActivityMarkers("ws", 3, time.Now()); ok {
		t.Fatal("cached a fold before the task event was visible")
	}
	hidden = false
	visible := []store.ActivityMarker{{TaskID: "task-1", LastEventID: 11}}
	if err := st.cacheActivityMarkers(t.Context(), "ws", 3, time.Time{}, visible); err != nil {
		t.Fatal(err)
	}
	got, ok := st.cachedActivityMarkers("ws", 3, time.Now())
	if !ok || len(got) != 1 || got[0].LastEventID != 11 {
		t.Fatalf("visible fold = %+v ok=%t, want event 11", got, ok)
	}
}
