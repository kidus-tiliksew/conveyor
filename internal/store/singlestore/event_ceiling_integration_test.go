package singlestore

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestEventCeilingsCountLateLowerIDSingleStoreIntegration commits two events
// in the reverse of their ID order through the store's own event writer. The
// maximum event ID of the activity validation and of the events page revision
// stays the same when the lower ID commits, and only the count shows it.
// Neither maximum therefore means that a reader saw every event up to it
// (component-persistence).
func TestEventCeilingsCountLateLowerIDSingleStoreIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID, taskID := "event-ceiling-"+core.NewTaskID(), "ceiling-"+core.NewTaskID()
	root := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.CreateWorkspace(root, workspaceID, workspaceID, &config.Config{Workspace: workspaceID}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(root, core.Task{ID: taskID, Workspace: workspaceID, Repo: "repo", Title: taskID, Branch: "conveyor/" + taskID, State: core.TaskRunning, NextStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(root, 5*time.Second)
	defer cancel()
	// Every read uses one instant, so no deadline passes between them.
	now := time.Now().UTC().Add(time.Hour).Truncate(time.Second)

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
		if got.revision, err = st.EventPageRevision(ctx, taskID); err != nil {
			t.Fatalf("%s: event page revision: %v", phase, err)
		}
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatalf("%s: list events: %v", phase, err)
		}
		for _, event := range events {
			got.visible = append(got.visible, event.ID)
		}
		slices.Sort(got.visible)
		return got
	}
	// A commit that spans partitions can show its rows after it returns, so
	// each check reads again until its rows are there or the case times out.
	// The baseline is complete when the ledger holds every counted event.
	before := read("baseline")
	for {
		var stored int64
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=?`, workspaceID).Scan(&stored); err != nil {
			t.Fatalf("baseline: stored events=%d, want %d: %v", stored, before.validation.EventCount, err)
		}
		if before = read("baseline"); stored == before.validation.EventCount {
			break
		}
	}
	var low, high, lowSession, highSession int64
	require := func(phase string, added int64, hidden int64, visible ...int64) {
		t.Helper()
		want := slices.Sorted(slices.Values(slices.Concat(before.visible, visible)))
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			got := read(phase)
			if hidden != 0 && slices.Contains(got.visible, hidden) {
				t.Fatalf("%s: uncommitted event %d is visible: %v", phase, hidden, got.visible)
			}
			if slices.Equal(got.visible, want) &&
				got.validation.EventCount == before.validation.EventCount+added && got.validation.EventMaxID == high &&
				got.revision.Count == before.revision.Count+added && got.revision.MaxID == high {
				return
			}
			last := fmt.Sprintf("task %s, sessions %d and %d: visible=%v want %v; activity validation count=%d max=%d; event page revision count=%d max=%d; want counts %d and %d, max=%d",
				taskID, lowSession, highSession, got.visible, want, got.validation.EventCount, got.validation.EventMaxID, got.revision.Count, got.revision.MaxID,
				before.validation.EventCount+added, before.revision.Count+added, high)
			if deadline, _ := ctx.Deadline(); time.Until(deadline) < time.Second {
				t.Fatalf("%s: %s", phase, last)
			}
			<-tick.C
		}
	}
	insert := func(tx *sql.Tx) (id, session int64, err error) {
		if id, err = insertEventWithID(ctx, tx, core.Event{TaskID: taskID, Kind: "fixture.ceiling", At: now}); err != nil {
			return 0, 0, err
		}
		err = tx.QueryRowContext(ctx, `SELECT CONNECTION_ID()`).Scan(&session)
		return id, session, err
	}
	err := st.withTx(ctx, func(lowTx *sql.Tx) error {
		var err error
		if low, lowSession, err = insert(lowTx); err != nil {
			return fmt.Errorf("insert the lower-ID event: %w", err)
		}
		if err = st.withTx(ctx, func(highTx *sql.Tx) error {
			var err error
			high, highSession, err = insert(highTx)
			return err
		}); err != nil {
			return fmt.Errorf("commit the higher-ID event: %w", err)
		}
		if low >= high || lowSession == highSession {
			return fmt.Errorf("allocated IDs %d then %d on sessions %d and %d, want rising IDs on two sessions", low, high, lowSession, highSession)
		}
		require("higher ID committed first", 1, low, high)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	require("lower ID committed late", 2, 0, low, high)
}
