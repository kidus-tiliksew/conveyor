package singlestore

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// updatedRangeFixture is one workspace of the SingleStore updated range
// tests.
type updatedRangeFixture struct {
	t    *testing.T
	st   *Store
	ctx  context.Context
	ws   string
	base time.Time
}

func newUpdatedRangeFixture(t *testing.T) *updatedRangeFixture {
	t.Helper()
	st := integrationStore(t)
	ws := "updated-range-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	return &updatedRangeFixture{t: t, st: st, ctx: ctx, ws: ws, base: time.Now().UTC().Add(time.Hour).Truncate(time.Second)}
}

func (f *updatedRangeFixture) task(title string) string {
	f.t.Helper()
	id := core.NewTaskID()
	if err := f.st.CreateTask(f.ctx, core.Task{ID: id, Workspace: f.ws, Repo: "conveyor", Title: title, BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// ids lists the IDs ListTasksFiltered, ListTasksFilteredWithoutBody, and
// ListTaskPage return for one updated range, and fails when they differ, a
// page total disagrees with its rows, or another workspace lists a task.
func (f *updatedRangeFixture) ids(from, to time.Time) []string {
	f.t.Helper()
	filter := store.TaskFilter{UpdatedFrom: from, UpdatedTo: to}
	idsOf := func(tasks []core.Task) []string {
		out := make([]string, len(tasks))
		for i, task := range tasks {
			out[i] = task.ID
		}
		return out
	}
	listed, err := f.st.ListTasksFiltered(f.ctx, filter)
	if err != nil {
		f.t.Fatal(err)
	}
	bodiless, err := f.st.ListTasksFilteredWithoutBody(f.ctx, filter)
	if err != nil {
		f.t.Fatal(err)
	}
	page, err := f.st.ListTaskPage(f.ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 100})
	if err != nil {
		f.t.Fatal(err)
	}
	got := idsOf(listed)
	if !slices.Equal(got, idsOf(bodiless)) || !slices.Equal(got, idsOf(page.Tasks)) || page.Total != len(got) {
		f.t.Fatalf("range [%s, %s): list %v, body-free list %v, page %v total %d", from, to, got, idsOf(bodiless), idsOf(page.Tasks), page.Total)
	}
	foreign, err := f.st.ListTasksFiltered(store.WithWorkspace(f.ctx, f.ws+"-foreign"), filter)
	if err != nil {
		f.t.Fatal(err)
	}
	if len(foreign) != 0 {
		f.t.Fatalf("another workspace lists %v", idsOf(foreign))
	}
	return got
}

// storedAndLedger reads a task's stored last event time and its newest
// committed ledger time, or its creation time before any event.
func (f *updatedRangeFixture) storedAndLedger(taskID string) (time.Time, time.Time) {
	f.t.Helper()
	var stored, created time.Time
	if err := f.st.db.QueryRowContext(f.ctx, `SELECT last_event_at, created_at FROM tasks WHERE workspace_id=? AND id=?`, f.ws, taskID).Scan(&stored, &created); err != nil {
		f.t.Fatal(err)
	}
	var newest sql.NullTime
	if err := f.st.db.QueryRowContext(f.ctx, `SELECT MAX(at) FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=?`, f.ws, taskID, taskID).Scan(&newest); err != nil {
		f.t.Fatal(err)
	}
	ledger := created
	if newest.Valid {
		ledger = newest.Time
	}
	return stored.UTC(), ledger.UTC()
}

// TestTaskUpdatedRangeBackfillIntegration proves the range over rows that
// predate migration 0060: after its backfill hook, a row with no event
// matches at its creation time and a row with events at its newest event
// time. Before the backfill the same rows match at their stored value, so
// the filter reads the stored column, not the ledger.
func TestTaskUpdatedRangeBackfillIntegration(t *testing.T) {
	f := newUpdatedRangeFixture(t)
	evented := f.task("pre-upgrade row with events")
	for _, at := range []time.Time{f.base.Add(10 * time.Second), f.base.Add(5 * time.Second)} {
		if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: evented, Kind: "task.note", ActorRole: core.ActorSystem, At: at, Payload: core.JSONPayload(map[string]any{"at": at})}); err != nil {
			t.Fatal(err)
		}
	}
	// A row with no event can only predate the store's creation event: copy
	// the evented row's columns into a new row with its own identity.
	quiet := core.NewTaskID()
	quietCreated := f.base.Add(2 * time.Second)
	rows, err := f.st.db.QueryContext(f.ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='tasks' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	// The computed hot-read columns take no value; SingleStore computes them.
	computed := map[string]bool{}
	for _, index := range hotReadIndexes {
		if index.table == "tasks" && index.column != "" {
			computed[index.column] = true
		}
	}
	var columns, values []string
	var args []any
	for rows.Next() {
		var column string
		if err = rows.Scan(&column); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		if computed[strings.ToLower(column)] {
			continue
		}
		columns = append(columns, "`"+column+"`")
		switch strings.ToLower(column) {
		case "id":
			values, args = append(values, "?"), append(args, quiet)
		case "branch":
			values, args = append(values, "?"), append(args, "conveyor/task-"+quiet)
		case "created_at":
			values, args = append(values, "?"), append(args, quietCreated)
		case "intake_key", "supersedes":
			values = append(values, "NULL")
		default:
			values = append(values, "`"+column+"`")
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	args = append(args, f.ws, evented)
	if _, err = f.st.db.ExecContext(f.ctx, `INSERT INTO tasks (`+strings.Join(columns, ",")+`) SELECT `+strings.Join(values, ",")+` FROM tasks WHERE workspace_id=? AND id=?`, args...); err != nil {
		t.Fatal(err)
	}
	// Before migration 0060 the column did not exist; its default fills it
	// with the migration's own clock. Give both rows one such value.
	stale := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err = f.st.db.ExecContext(f.ctx, `UPDATE tasks SET last_event_at=? WHERE workspace_id=? AND id IN (?,?)`, stale, f.ws, evented, quiet); err != nil {
		t.Fatal(err)
	}
	if got := f.ids(stale, stale.Add(time.Microsecond)); !slices.Equal(got, []string{quiet, evented}) {
		t.Fatalf("stale stored range = %v, want both rows: the filter reads the stored column", got)
	}
	if err = f.st.migrateTaskActivityMarkerColumns(f.ctx); err != nil {
		t.Fatal(err)
	}
	for task, want := range map[string]time.Time{evented: f.base.Add(10 * time.Second), quiet: quietCreated} {
		stored, ledger := f.storedAndLedger(task)
		if !stored.Equal(want) || !stored.Equal(ledger) {
			t.Fatalf("backfilled %s stored=%s ledger=%s, want %s", task, stored, ledger, want)
		}
	}
	for _, c := range []struct {
		from, to time.Time
		want     []string
	}{
		{quietCreated, quietCreated.Add(time.Microsecond), []string{quiet}},
		{f.base.Add(10 * time.Second), time.Time{}, []string{evented}},
		{f.base.Add(5 * time.Second), f.base.Add(10 * time.Second), nil},
		{quietCreated, f.base.Add(11 * time.Second), []string{quiet, evented}},
		{stale, stale.Add(time.Microsecond), nil},
	} {
		if got := f.ids(c.from, c.to); !slices.Equal(got, c.want) {
			t.Fatalf("range [%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// TestTaskUpdatedRangeLateCommitIntegration commits events out of order
// through the store's own event insert and commit preparation, in the order
// a late commit produces: a lower-time event that commits after a newer one,
// and a lower-ID event with a newer time that commits after a higher-ID
// event. After each commit the stored value equals the committed ledger,
// and the range lists the task by that value.
func TestTaskUpdatedRangeLateCommitIntegration(t *testing.T) {
	f := newUpdatedRangeFixture(t)
	older, newer := f.base.Add(10*time.Second), f.base.Add(20*time.Second)
	type held struct {
		tx *sql.Tx
		id int64
	}
	insert := func(taskID string, at time.Time) held {
		t.Helper()
		tx, err := f.st.db.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		f.st.beginNotices(tx)
		t.Cleanup(func() {
			_ = tx.Rollback()
			finishNotices(tx, false)
		})
		id, err := insertEventWithID(f.ctx, tx, core.Event{TaskID: taskID, Kind: "task.note", ActorRole: core.ActorSystem, At: at, Payload: core.JSONPayload(map[string]any{"at": at})})
		if err != nil {
			t.Fatal(err)
		}
		return held{tx: tx, id: id}
	}
	commit := func(h held) {
		t.Helper()
		if err := commitTx(f.ctx, h.tx); err != nil {
			t.Fatal(err)
		}
		finishNotices(h.tx, true)
	}
	check := func(taskID string, want time.Time) {
		t.Helper()
		stored, ledger := f.storedAndLedger(taskID)
		if !stored.Equal(ledger) || !stored.Equal(want) {
			t.Fatalf("task %s stored=%s committed ledger=%s, want %s", taskID, stored, ledger, want)
		}
		if got := f.ids(want, want.Add(time.Microsecond)); !slices.Contains(got, taskID) {
			t.Fatalf("range at the stored value %s = %v, want %s", want, got, taskID)
		}
		for _, other := range []time.Time{older, newer} {
			if other.Equal(want) {
				continue
			}
			if got := f.ids(other, other.Add(time.Microsecond)); slices.Contains(got, taskID) {
				t.Fatalf("range at %s lists %s, whose stored value is %s", other, taskID, want)
			}
		}
	}

	t.Run("lower time commits late", func(t *testing.T) {
		task := f.task("lower-time late commit")
		late := insert(task, older)
		early := insert(task, newer)
		commit(early)
		check(task, newer)
		commit(late)
		check(task, newer)
	})
	t.Run("lower ID with a newer time commits late", func(t *testing.T) {
		task := f.task("lower-ID late commit")
		late := insert(task, newer)
		early := insert(task, older)
		if late.id >= early.id {
			t.Fatalf("event IDs late=%d early=%d, want the late commit's lower", late.id, early.id)
		}
		commit(early)
		check(task, older)
		commit(late)
		check(task, newer)
	})
}
