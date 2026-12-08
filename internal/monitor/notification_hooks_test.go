package monitor_test

// The monitor calls the drift hook once for each drift record that its write
// stored fresh, after that write returns. A repeated delivery of the same
// observation is not fresh and calls nothing (component-operator-
// notifications, Category mapping, invariants 13 and 14).

import (
	"context"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/monitor"
)

func TestNotificationHookFreshDriftOnly(t *testing.T) {
	service, _, ctx := testService(t)
	var notified []monitor.Drift
	service.NotifyDrift = func(_ context.Context, drift monitor.Drift) { notified = append(notified, drift) }
	observation := monitor.Observation{
		Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: "sha-notify",
		SourceURL: "https://github.example/commit/sha-notify", CommitSHA: "sha-notify",
	}
	if _, err := service.Process(ctx, observation); err != nil {
		t.Fatal("first observation failed")
	}
	if _, err := service.Process(ctx, observation); err != nil {
		t.Fatal("repeated observation failed")
	}
	if len(notified) != 1 {
		t.Fatalf("drift hook calls = %d, want 1 for one stored drift", len(notified))
	}
	status, err := service.Status(ctx)
	if err != nil || status.DriftCount != 1 {
		t.Fatal("status read failed")
	}
	if notified[0].ID != status.Drift[0].ID || notified[0].WorkspaceID == "" || notified[0].Repository != "conveyor" {
		t.Fatal("the hook did not receive the stored drift record")
	}
}

func TestNotificationHookNilDriftHook(t *testing.T) {
	service, _, ctx := testService(t)
	if _, err := service.Process(ctx, monitor.Observation{
		Repository: "conveyor", Kind: monitor.Revert, OccurrenceID: "sha-quiet",
		SourceURL: "https://github.example/commit/sha-quiet", CommitSHA: "sha-quiet",
	}); err != nil {
		t.Fatal("an observation with no drift hook failed")
	}
}
