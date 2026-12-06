package storetest

import (
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// RunTaskUpdatedRangeConformance pins the updated_from and updated_to task
// filters (component-web-task-surfaces invariant 6; component-persistence
// invariant 39). Updated is the task's stored last event time, which every
// store append path keeps equal to its newest ledger event time, or its
// creation time before any event, once both writes are visible. Every event
// here is written through the store, so the suite compares each list, page,
// and total with that ledger value: the lower bound is inclusive, the upper
// bound exclusive, absent bounds select every task, and the lists keep
// their creation order (created_at descending, then ID). A later append
// with an older time does not move a task back, equal times sit on the same
// side of a bound, another workspace pages none of the tasks, and an empty
// or inverted range is refused.
func RunTaskUpdatedRangeConformance(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	base := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	second := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	created := 0
	newTask := func(title string) core.Task {
		t.Helper()
		created++
		task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Source: "test", Title: title, Repo: "conveyor", BaseBranch: "main",
			State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: base.Add(-time.Duration(100-created) * time.Minute)}
		task.Branch = "conveyor/task-" + task.ID
		requireOK(t, st.CreateTask(ctx, task))
		return task
	}
	appendAt := func(task core.Task, at time.Time) {
		t.Helper()
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "task.note", ActorRole: core.ActorSystem, At: at, Payload: core.JSONPayload(map[string]any{"at": at})}))
	}

	quiet := newTask("range quiet")
	older := newTask("range later append with an older time")
	appendAt(older, second(10))
	appendAt(older, second(1))
	tiedFirst := newTask("range tie first")
	appendAt(tiedFirst, second(20))
	tiedSecond := newTask("range tie second")
	appendAt(tiedSecond, second(20))
	latest := newTask("range latest")
	appendAt(latest, second(5))
	appendAt(latest, second(30))

	// The ledger value of every task in the workspace: its newest event
	// time, or its creation time before any event.
	tasks, err := st.ListTasksFiltered(ctx, store.TaskFilter{})
	requireOK(t, err)
	updated := map[string]time.Time{}
	for _, task := range tasks {
		events, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		last := task.CreatedAt
		if len(events) > 0 {
			last = events[0].At
			for _, event := range events {
				if event.At.After(last) {
					last = event.At
				}
			}
		}
		updated[task.ID] = last.UTC()
	}
	for task, want := range map[string]time.Time{older.ID: second(10), tiedFirst.ID: second(20), tiedSecond.ID: second(20), latest.ID: second(30)} {
		if !updated[task].Equal(want) {
			t.Fatalf("ledger updated time of %s = %s, want %s", task, updated[task], want)
		}
	}
	if !updated[quiet.ID].Before(base) {
		t.Fatalf("a task with no appended event has updated time %s, want its creation event before %s", updated[quiet.ID], base)
	}
	// The creation order every list keeps.
	ordered := slices.Clone(tasks)
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].CreatedAt.Equal(ordered[j].CreatedAt) {
			return ordered[i].CreatedAt.After(ordered[j].CreatedAt)
		}
		return ordered[i].ID < ordered[j].ID
	})
	expect := func(from, to time.Time) []string {
		var out []string
		for _, task := range ordered {
			at := updated[task.ID]
			if (from.IsZero() || !at.Before(from)) && (to.IsZero() || at.Before(to)) {
				out = append(out, task.ID)
			}
		}
		return out
	}
	ids := func(tasks []core.Task) []string {
		out := make([]string, len(tasks))
		for i, task := range tasks {
			out[i] = task.ID
		}
		return out
	}

	for _, c := range []struct {
		name     string
		from, to time.Time
		want     []string
	}{
		{"absent bounds", time.Time{}, time.Time{}, nil},
		{"inclusive lower bound at a tie", second(20), time.Time{}, []string{latest.ID, tiedSecond.ID, tiedFirst.ID}},
		{"exclusive upper bound at a tie", time.Time{}, second(20), []string{older.ID, quiet.ID}},
		{"combined bounds", second(10), second(30), []string{tiedSecond.ID, tiedFirst.ID, older.ID}},
		{"one-microsecond window on a tie", second(20), second(20).Add(time.Microsecond), []string{tiedSecond.ID, tiedFirst.ID}},
		{"an older later append does not move a task back", second(1), second(2), []string{}},
		{"range after every task", second(31), time.Time{}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			want := expect(c.from, c.to)
			if c.want != nil && !slices.Equal(want, c.want) {
				t.Fatalf("ledger membership = %v, want %v", want, c.want)
			}
			if c.name == "absent bounds" && len(want) != len(tasks) {
				t.Fatalf("absent bounds select %d of %d tasks", len(want), len(tasks))
			}
			filter := store.TaskFilter{UpdatedFrom: c.from, UpdatedTo: c.to}
			listed, err := st.ListTasksFiltered(ctx, filter)
			requireOK(t, err)
			if got := ids(listed); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
				t.Fatalf("ListTasksFiltered = %v, want %v", got, want)
			}
			bodiless, err := st.ListTasksFilteredWithoutBody(ctx, filter)
			requireOK(t, err)
			if got := ids(bodiless); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
				t.Fatalf("ListTasksFilteredWithoutBody = %v, want %v", got, want)
			}
			var paged []string
			for offset := 0; ; offset += 2 {
				page, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 2, Offset: offset})
				requireOK(t, err)
				if page.Total != len(want) {
					t.Fatalf("ListTaskPage offset %d total = %d, want %d", offset, page.Total, len(want))
				}
				paged = append(paged, ids(page.Tasks)...)
				if len(page.Tasks) < 2 {
					break
				}
			}
			if !slices.Equal(paged, want) && !(len(paged) == 0 && len(want) == 0) {
				t.Fatalf("ListTaskPage pages = %v, want %v", paged, want)
			}
			operations, err := st.ListTaskOperations(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 100})
			requireOK(t, err)
			if got := ids(operations.Tasks); operations.Total != len(want) || (!slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0)) {
				t.Fatalf("ListTaskOperations = %v total %d, want %v", got, operations.Total, want)
			}
			// Another workspace pages none of these tasks in any range. The
			// SQL backends' own range tests also check their unpaged lists.
			foreign := store.WithWorkspace(ctx, x.Workspace+"-updated-range-foreign")
			otherPage, err := st.ListTaskPage(foreign, store.TaskOperationsQuery{TaskFilter: filter, Limit: 10})
			requireOK(t, err)
			otherOperations, err := st.ListTaskOperations(foreign, store.TaskOperationsQuery{TaskFilter: filter, Limit: 10})
			requireOK(t, err)
			if len(otherPage.Tasks) != 0 || otherPage.Total != 0 || len(otherOperations.Tasks) != 0 || otherOperations.Total != 0 {
				t.Fatalf("foreign workspace pages %v total %d and operations %v total %d", ids(otherPage.Tasks), otherPage.Total, ids(otherOperations.Tasks), otherOperations.Total)
			}
		})
	}

	t.Run("empty and inverted ranges are refused", func(t *testing.T) {
		for _, filter := range []store.TaskFilter{
			{UpdatedFrom: second(20), UpdatedTo: second(20)},
			{UpdatedFrom: second(21), UpdatedTo: second(20)},
		} {
			label := fmt.Sprintf("[%s, %s)", filter.UpdatedFrom.Format(time.RFC3339), filter.UpdatedTo.Format(time.RFC3339))
			if _, err := st.ListTasksFiltered(ctx, filter); err == nil {
				t.Fatalf("ListTasksFiltered accepted %s", label)
			}
			if _, err := st.ListTasksFilteredWithoutBody(ctx, filter); err == nil {
				t.Fatalf("ListTasksFilteredWithoutBody accepted %s", label)
			}
			if _, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 2}); err == nil {
				t.Fatalf("ListTaskPage accepted %s", label)
			}
			if _, err := st.ListTaskOperations(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: 2}); err == nil {
				t.Fatalf("ListTaskOperations accepted %s", label)
			}
		}
	})
}
