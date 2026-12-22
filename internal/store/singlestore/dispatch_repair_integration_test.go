package singlestore

import (
	"context"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/dispatchfailurefixture"
)

// TestDispatchRepairSingleStoreIntegration runs start-up repair of an exhausted
// dispatch job and checks that the job's claim row names its dispatch.failed
// event, both when the repair command records the failure and when
// RecordDispatchFailure does. The next holder of the claim waits for the event
// the row names, which closes the gap a commit across partitions leaves
// (component-durable-queue rule 9). The visibility delay itself cannot be
// forced, so this proves the row, not that a delay occurred.
func TestDispatchRepairSingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	dispatchfailurefixture.RunRepair(t, st, func(t *testing.T, ctx context.Context, taskID, jobID string) {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		var want claimedRecord
		for _, event := range events {
			if event.Kind == store.DispatchFailedEventKind {
				want = claimedRecord{Table: claimedEventsTable, ID: event.ID}
			}
		}
		var holder string
		if err := st.db.QueryRowContext(ctx, "SELECT holder FROM conveyor_locks WHERE `key`=?", lockRowKey(dispatchFailureClaimKey(documentWorkspace(ctx), taskID, jobID))).Scan(&holder); err != nil {
			t.Fatalf("read the failure claim: %v", err)
		}
		if want.ID == 0 || holder != want.holder() {
			t.Fatalf("claim holder=%q, want %q", holder, want.holder())
		}
	})
}
