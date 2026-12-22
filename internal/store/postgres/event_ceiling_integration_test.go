package postgres

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestEventCeilingsCountLateLowerIDPostgresIntegration commits two events in
// the reverse of their ID order. The maximum event ID of the activity
// validation and of the events page revision stays the same when the lower ID
// commits, and only the count shows it. Neither maximum therefore means that
// a reader saw every event up to it (component-persistence).
func TestEventCeilingsCountLateLowerIDPostgresIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	root := store.WithActor(context.Background(), store.SystemActor())
	st, err := Open(root, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	workspaceID := "event-ceiling-" + core.NewTaskID()
	if _, err = st.CreateWorkspace(store.WithActor(root, store.Actor{ID: "test", Role: core.ActorHuman}), workspaceID, "Event ceiling "+workspaceID, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(store.WithWorkspace(root, workspaceID), 5*time.Second)
	defer cancel()
	task := isolationTask(workspaceID, "ceiling-"+core.NewTaskID())
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	// Every read uses one instant, so no deadline passes between them.
	now := time.Now().UTC().Add(time.Hour)

	type snapshot struct {
		validation store.ActivityValidation
		revision   store.EventPageRevision
		visible    []int64
	}
	read := func(phase string) snapshot {
		t.Helper()
		var got snapshot
		var err error
		if got.validation, err = st.ReadActivityValidation(ctx, now); err != nil {
			t.Fatalf("%s: activity validation: %v", phase, err)
		}
		if got.revision, err = st.EventPageRevision(ctx, task.ID); err != nil {
			t.Fatalf("%s: event page revision: %v", phase, err)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatalf("%s: list events: %v", phase, err)
		}
		for _, event := range events {
			got.visible = append(got.visible, event.ID)
		}
		return got
	}
	insert := func(name string) (pgx.Tx, int64) {
		t.Helper()
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin the %s transaction: %v", name, err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		actor := store.SystemActor()
		var id int64
		if err = tx.QueryRow(ctx, `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'fixture.ceiling',$3,$4,'{}',$5) RETURNING id`,
			workspaceID, task.ID, actor.ID, string(actor.Role), now).Scan(&id); err != nil {
			t.Fatalf("insert the %s event: %v", name, err)
		}
		return tx, id
	}

	before := read("baseline")
	lowTx, low := insert("lower-ID")
	highTx, high := insert("higher-ID")
	if low >= high {
		t.Fatalf("allocated IDs %d then %d, want them rising", low, high)
	}
	require := func(phase string, got snapshot, added int64, visible ...int64) {
		t.Helper()
		if got.validation.EventCount != before.validation.EventCount+added || got.validation.EventMaxID != high {
			t.Errorf("%s: activity validation count=%d max=%d, want count=%d max=%d", phase, got.validation.EventCount, got.validation.EventMaxID, before.validation.EventCount+added, high)
		}
		if got.revision.Count != before.revision.Count+added || got.revision.MaxID != high {
			t.Errorf("%s: event page revision count=%d max=%d, want count=%d max=%d", phase, got.revision.Count, got.revision.MaxID, before.revision.Count+added, high)
		}
		if want := slices.Concat(before.visible, visible); !slices.Equal(slices.Sorted(slices.Values(got.visible)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: visible event IDs=%v, want %v", phase, got.visible, want)
		}
	}
	if err = highTx.Commit(ctx); err != nil {
		t.Fatalf("commit the higher-ID event: %v", err)
	}
	require("higher ID committed first", read("higher ID committed first"), 1, high)
	if err = lowTx.Commit(ctx); err != nil {
		t.Fatalf("commit the lower-ID event: %v", err)
	}
	require("lower ID committed late", read("lower ID committed late"), 2, low, high)
}
