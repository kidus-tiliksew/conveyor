package singlestore

import (
	"testing"
	"time"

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
