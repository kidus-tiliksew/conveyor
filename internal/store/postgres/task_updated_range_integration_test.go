package postgres

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// TestTaskUpdatedRangeBindingsReadStoredColumn inspects the list and count
// statements the updated range executes: each bound compares the stored
// tasks.last_event_at column directly, and no statement reads a correlated
// newest event (component-web-task-surfaces invariant 6;
// component-persistence invariant 39).
func TestTaskUpdatedRangeBindingsReadStoredColumn(t *testing.T) {
	correlated := regexp.MustCompile(`(?i)max\(\s*e\.at\s*\)`)
	for path, want := range map[string]int{"queries/control_plane.sql": 3, "db/control_plane.sql.go": 2} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := string(raw)
		if correlated.MatchString(source) {
			t.Fatalf("%s still reads a correlated newest event time", path)
		}
		lower, upper := "t.last_event_at >= ", "t.last_event_at < "
		if path == "db/control_plane.sql.go" {
			lower, upper = "($10::timestamptz IS NULL OR t.last_event_at >= $10)", "($11::timestamptz IS NULL OR t.last_event_at < $11)"
		}
		if got := strings.Count(source, lower); got != want {
			t.Fatalf("%s holds %d lower bounds on the stored column, want %d", path, got, want)
		}
		if got := strings.Count(source, upper); got != want {
			t.Fatalf("%s holds %d upper bounds on the stored column, want %d", path, got, want)
		}
	}
}

// rangeIDs lists the IDs ListTasksFiltered, ListTasksFilteredWithoutBody,
// and ListTaskPage return for one updated range, and fails when they differ
// or a page total disagrees with its rows.
func rangeIDs(t *testing.T, st *Store, ctx context.Context, from, to time.Time) []string {
	t.Helper()
	filter := store.TaskFilter{UpdatedFrom: from, UpdatedTo: to}
	ids := func(tasks []core.Task) []string {
		out := make([]string, len(tasks))
		for i, task := range tasks {
			out[i] = task.ID
		}
		return out
	}
	listed, err := st.ListTasksFiltered(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	bodiless, err := st.ListTasksFilteredWithoutBody(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	page, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	got := ids(listed)
	if !slices.Equal(got, ids(bodiless)) || !slices.Equal(got, ids(page.Tasks)) || page.Total != len(got) {
		t.Fatalf("range [%s, %s): list %v, body-free list %v, page %v total %d", from, to, got, ids(bodiless), ids(page.Tasks), page.Total)
	}
	foreign, err := st.ListTasksFiltered(store.WithWorkspace(ctx, documentForeignWorkspace(ctx)), filter)
	if err != nil {
		t.Fatal(err)
	}
	if len(foreign) != 0 {
		t.Fatalf("another workspace lists %v", ids(foreign))
	}
	return got
}

func documentForeignWorkspace(ctx context.Context) string { return workspace(ctx) + "-foreign" }

// storedAndLedger reads a task's stored last event time and the newest
// committed ledger time, or its creation time before any event.
func storedAndLedger(t *testing.T, st *Store, ctx context.Context, taskID string) (time.Time, time.Time) {
	t.Helper()
	var stored, ledger time.Time
	if err := st.pool.QueryRow(ctx, `SELECT t.last_event_at, COALESCE((SELECT max(e.at) FROM events e WHERE e.task_id=t.id), t.created_at)
		FROM tasks t WHERE t.workspace_id=$1 AND t.id=$2`, workspace(ctx), taskID).Scan(&stored, &ledger); err != nil {
		t.Fatal(err)
	}
	return stored.UTC(), ledger.UTC()
}

// TestTaskUpdatedRangeBackfillIntegration proves the range over rows that
// predate migration 189: after its backfill, a row with no event matches at
// its creation time and a row with events at its newest event time. Before
// the backfill the same rows match at their stored value, so the filter
// reads the stored column, not the ledger.
func TestTaskUpdatedRangeBackfillIntegration(t *testing.T) {
	s := newMarkerFoldSeed(t)
	base := s.now.Add(time.Hour).Truncate(time.Second)
	evented := s.task("pre-upgrade row with events")
	s.eventAt(evented, "", "task.note", `{"n":1}`, base.Add(10*time.Second))
	s.eventAt(evented, "", "task.note", `{"n":2}`, base.Add(5*time.Second))
	// A row with no event can only predate the store's creation event: copy
	// the evented row's columns into a new row with its own identity.
	quiet := core.NewTaskID()
	quietCreated := base.Add(2 * time.Second)
	if _, err := s.st.pool.Exec(s.ctx, `INSERT INTO tasks
		SELECT (jsonb_populate_record(NULL::tasks, to_jsonb(t) || jsonb_build_object('id', $3::text, 'branch', 'conveyor/task-' || $3::text, 'intake_key', NULL, 'supersedes', NULL, 'created_at', $4::timestamptz))).*
		FROM tasks t WHERE t.workspace_id=$1 AND t.id=$2`, s.ws, evented, quiet, quietCreated); err != nil {
		t.Fatal(err)
	}
	// Before migration 189 the column did not exist; its default fills it
	// with the migration's own clock. Give both rows one such value.
	stale := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.st.pool.Exec(s.ctx, `UPDATE tasks SET last_event_at=$3 WHERE workspace_id=$1 AND id=ANY($2::text[])`, s.ws, []string{evented, quiet}, stale); err != nil {
		t.Fatal(err)
	}
	if got := rangeIDs(t, s.st, s.ctx, stale, stale.Add(time.Microsecond)); !slices.Equal(got, []string{quiet, evented}) {
		t.Fatalf("stale stored range = %v, want both rows: the filter reads the stored column", got)
	}
	migration, err := migrationFiles.ReadFile("migrations/189_task_activity_marker_columns.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.st.pool.Exec(s.ctx, string(migration)); err != nil {
		t.Fatal(err)
	}
	for task, want := range map[string]time.Time{evented: base.Add(10 * time.Second), quiet: quietCreated} {
		stored, ledger := storedAndLedger(t, s.st, s.ctx, task)
		if !stored.Equal(want) || !stored.Equal(ledger) {
			t.Fatalf("backfilled %s stored=%s ledger=%s, want %s", task, stored, ledger, want)
		}
	}
	for _, c := range []struct {
		from, to time.Time
		want     []string
	}{
		{quietCreated, quietCreated.Add(time.Microsecond), []string{quiet}},
		{base.Add(10 * time.Second), time.Time{}, []string{evented}},
		{base.Add(5 * time.Second), base.Add(10 * time.Second), nil},
		{quietCreated, base.Add(11 * time.Second), []string{quiet, evented}},
		{stale, stale.Add(time.Microsecond), nil},
	} {
		if got := rangeIDs(t, s.st, s.ctx, c.from, c.to); !slices.Equal(got, c.want) {
			t.Fatalf("range [%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// TestTaskUpdatedRangeLateCommitIntegration commits events out of order
// through the store's insert and task refresh, in the order a late commit
// produces: a lower-time event that commits after a newer one, and a
// lower-ID event with a newer time that commits after a higher-ID event.
// After each commit the stored value equals the committed ledger, and the
// range lists the task by that value.
func TestTaskUpdatedRangeLateCommitIntegration(t *testing.T) {
	s := newMarkerFoldSeed(t)
	base := s.now.Add(time.Hour).Truncate(time.Second)
	older, newer := base.Add(10*time.Second), base.Add(20*time.Second)
	begin := func() pgx.Tx {
		t.Helper()
		tx, err := s.st.pool.Begin(s.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		return tx
	}
	insert := func(tx pgx.Tx, taskID string, at time.Time) int64 {
		t.Helper()
		row, err := db.New(tx).InsertEvent(s.ctx, db.InsertEventParams{TaskID: nullableText(taskID), Kind: "task.note", ActorID: "system", ActorRole: string(core.ActorSystem), PayloadJson: []byte(`{}`), At: timestamp(at)})
		if err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	refreshAndCommit := func(tx pgx.Tx, taskID string) {
		t.Helper()
		if err := refreshTaskActivityColumns(s.ctx, tx, taskID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(s.ctx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(taskID string, want time.Time) {
		t.Helper()
		stored, ledger := storedAndLedger(t, s.st, s.ctx, taskID)
		if !stored.Equal(ledger) || !stored.Equal(want) {
			t.Fatalf("task %s stored=%s committed ledger=%s, want %s", taskID, stored, ledger, want)
		}
		if got := rangeIDs(t, s.st, s.ctx, want, want.Add(time.Microsecond)); !slices.Contains(got, taskID) {
			t.Fatalf("range at the stored value %s = %v, want %s", want, got, taskID)
		}
		for _, other := range []time.Time{older, newer} {
			if other.Equal(want) {
				continue
			}
			if got := rangeIDs(t, s.st, s.ctx, other, other.Add(time.Microsecond)); slices.Contains(got, taskID) {
				t.Fatalf("range at %s lists %s, whose stored value is %s", other, taskID, want)
			}
		}
	}

	t.Run("lower time commits late", func(t *testing.T) {
		task := s.task("lower-time late commit")
		late := begin()
		lateID := insert(late, task, older)
		early := begin()
		earlyID := insert(early, task, newer)
		if lateID >= earlyID {
			t.Fatalf("event IDs late=%d early=%d, want the late commit's lower", lateID, earlyID)
		}
		refreshAndCommit(early, task)
		check(task, newer)
		refreshAndCommit(late, task)
		check(task, newer)
	})
	t.Run("lower ID with a newer time commits late", func(t *testing.T) {
		task := s.task("lower-ID late commit")
		late := begin()
		lateID := insert(late, task, newer)
		early := begin()
		earlyID := insert(early, task, older)
		if lateID >= earlyID {
			t.Fatalf("event IDs late=%d early=%d, want the late commit's lower", lateID, earlyID)
		}
		refreshAndCommit(early, task)
		check(task, older)
		refreshAndCommit(late, task)
		check(task, newer)
	})
}
