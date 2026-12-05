package singlestore

import (
	"encoding/json"
	"sync/atomic"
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

func TestPeerRevisionDropsZeroHorizonCache(t *testing.T) {
	st := &Store{}
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	st.storeActivityMarkers("ws", 7, time.Time{}, []store.ActivityMarker{{TaskID: "task-1"}})
	st.applyPeerMarkerRevisions(map[string]int64{"ws": 7})
	if _, ok := st.cachedActivityMarkersCurrent("ws", now.Add(24*time.Hour)); !ok {
		t.Fatal("matching peer revision dropped the zero-horizon cache")
	}
	st.applyPeerMarkerRevisions(map[string]int64{"other": 9})
	if _, ok := st.cachedActivityMarkersCurrent("ws", now); !ok {
		t.Fatal("another workspace's revision dropped this cache")
	}
	st.applyPeerMarkerRevisions(map[string]int64{"ws": 8})
	if _, ok := st.cachedActivityMarkersCurrent("ws", now); ok {
		t.Fatal("a newer peer revision left the zero-horizon cache")
	}
}
func TestOldFillAfterPeerRevisionDoesNotInstall(t *testing.T) {
	st := &Store{}
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	st.applyPeerMarkerRevisions(map[string]int64{"ws": 8})
	st.storeActivityMarkersAt("ws", st.markerGen.Load(), 7, time.Time{}, []store.ActivityMarker{{TaskID: "old"}})
	if _, ok := st.cachedActivityMarkersCurrent("ws", now); ok {
		t.Fatal("an older fill installed after the peer revision")
	}
	st.storeActivityMarkersAt("ws", st.markerGen.Load(), 8, time.Time{}, []store.ActivityMarker{{TaskID: "current"}})
	got, ok := st.cachedActivityMarkersCurrent("ws", now.Add(24*time.Hour))
	if !ok || len(got) != 1 || got[0].TaskID != "current" {
		t.Fatal("matching peer revision rejected the fill")
	}
}

func TestActivityMarkerCacheHorizonSeesDependencyStallOnStoredOrder(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	lease := now.Add(time.Minute)
	deadline := now.Add(time.Hour)
	stored := core.WorkOrder{
		ID: "impl-1", TaskID: "task-1", Stage: core.StageImplement, State: core.WorkOrderClaimed,
		ClaimantID: core.TaskRunClaimantID("ada"), LeaseExpiresAt: lease, ExecutionDeadline: deadline,
	}
	projected := stored
	projected.BlockingTaskIDs = []string{"dep-1"}
	projected.UnsatisfiableTaskIDs = []string{"dep-1"}
	decorated := storedHorizonOrder(stored, projected)
	if !decorated.LeaseExpiresAt.Equal(lease) || !decorated.ExecutionDeadline.Equal(deadline) {
		t.Fatal("dependency metadata replaced the stored deadlines")
	}
	rows := []markerRow{{taskID: "task-1", state: core.TaskRunning}}
	got := activityMarkerCacheHorizon(rows, map[string][]core.WorkOrder{"task-1": {decorated}}, nil, now, time.Time{})
	if !got.Equal(lease) {
		t.Fatalf("dependency stall horizon = %s, want %s", got, lease)
	}
	bare := activityMarkerCacheHorizon(rows, map[string][]core.WorkOrder{"task-1": {stored}}, nil, now, time.Time{})
	if !bare.IsZero() {
		t.Fatalf("undecorated horizon = %s, want zero", bare)
	}
}

func TestListActivityMarkersCacheHitIssuesNoStatement(t *testing.T) {
	st := &Store{}
	now := time.Now().UTC()
	st.storeActivityMarkers("ws", 7, now.Add(time.Hour), []store.ActivityMarker{{TaskID: "task-1"}})
	var statements atomic.Int64
	ctx := withBackendStatementCounter(store.WithWorkspace(t.Context(), "ws"), &statements)
	got, err := st.ListActivityMarkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if statements.Load() != 0 {
		t.Fatalf("cache hit issued %d statements", statements.Load())
	}
	if len(got) != 1 || got[0].TaskID != "task-1" {
		t.Fatalf("markers=%+v", got)
	}
	st.invalidateActivityMarkerCache()
	if _, ok := st.cachedActivityMarkersCurrent("ws", now); ok {
		t.Fatal("invalidated cache still hit")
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

func TestActivityMarkerCacheHorizonKeepsExecutionDeadlineAfterLeaseExpiry(t *testing.T) {
	now := time.Date(2026, 12, 5, 16, 2, 0, 0, time.UTC)
	lease := now.Add(-time.Minute)
	deadline := now.Add(time.Hour)
	order := core.WorkOrder{
		ID: "review-1", TaskID: "task-1", JobID: "job-1", Stage: core.StageReview, State: core.WorkOrderClaimed,
		ClaimantID: "user:ada", LeaseExpiresAt: lease, ExecutionDeadline: deadline,
		ExecutionStartedAt: lease.Add(-time.Minute),
	}
	payload, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	rows := []markerRow{{taskID: "task-1", state: core.TaskRunning}}
	orders := map[string][]core.WorkOrder{"task-1": {order}}
	events := map[string][]core.Event{"task-1": {{
		TaskID: "task-1", JobID: "job-1", Kind: "work_order.claimed", At: order.ExecutionStartedAt, Payload: payload,
	}}}
	got := activityMarkerCacheHorizon(rows, orders, events, now, time.Time{})
	if !got.Equal(deadline) {
		t.Fatalf("execution deadline horizon = %s, want %s", got, deadline)
	}
	st := &Store{}
	st.storeActivityMarkers("ws", 7, got, []store.ActivityMarker{{TaskID: "task-1"}})
	if _, ok := st.cachedActivityMarkers("ws", 7, now); !ok {
		t.Fatal("cache miss before the stored execution deadline")
	}
	if _, ok := st.cachedActivityMarkers("ws", 7, deadline); ok {
		t.Fatal("cache hit at the stored execution deadline")
	}
}

func TestActivityMarkerCacheRebuildsWhenEventAppearsBeforeAdmission(t *testing.T) {
	st := &Store{}
	hidden := true
	hook := func(string) (bool, error) { return !hidden, nil }
	markerVisibilityHook.Store(&hook)
	t.Cleanup(func() { markerVisibilityHook.Store(nil) })
	stale := []store.ActivityMarker{{TaskID: "task-1", LastEventID: 10}}
	failure := &store.ForgeFailure{Category: "publication", Detail: "forge publication failed"}
	visible := []store.ActivityMarker{{TaskID: "task-1", LastEventID: 11, ForgeFailure: failure}}
	folds := 0
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	got, err := st.admitActivityMarkers(t.Context(), "ws", 3, now, func() ([]store.ActivityMarker, time.Time, error) {
		folds++
		if hidden {
			hidden = false
			return stale, time.Time{}, nil
		}
		return visible, time.Time{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if folds != 2 || len(got) != 1 || got[0].ForgeFailure == nil {
		t.Fatalf("admission folds=%d markers=%+v, want a rebuilt failure", folds, got)
	}
	cached, ok := st.cachedActivityMarkers("ws", 3, now)
	if !ok || len(cached) != 1 || cached[0].ForgeFailure == nil || cached[0].ForgeFailure.Detail != failure.Detail {
		t.Fatalf("cached fold = %+v ok=%t, want the publication failure", cached, ok)
	}
	if _, ok := st.cachedActivityMarkers("ws", 4, now); ok {
		t.Fatal("a later revision reused the admitted fold")
	}
}

func TestActivityMarkerCacheSkipsHiddenFold(t *testing.T) {
	st := &Store{}
	hook := func(string) (bool, error) { return false, nil }
	markerVisibilityHook.Store(&hook)
	t.Cleanup(func() { markerVisibilityHook.Store(nil) })
	now := time.Date(2026, 12, 5, 16, 0, 0, 0, time.UTC)
	got, err := st.admitActivityMarkers(t.Context(), "ws", 3, now, func() ([]store.ActivityMarker, time.Time, error) {
		return []store.ActivityMarker{{TaskID: "task-1"}}, time.Time{}, nil
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("hidden fold = %+v err=%v", got, err)
	}
	if _, ok := st.cachedActivityMarkers("ws", 3, now); ok {
		t.Fatal("cached a fold while the task event was hidden")
	}
}
