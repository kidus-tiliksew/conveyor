package singlestore

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// taskMapEdgeRowsFixture serves prepared edge rows and fails where a case asks.
type taskMapEdgeRowsFixture struct {
	rows              [][5]any
	scanErrAt         int
	scanErr, rowsErr  error
	closeErr          error
	scans, errs, ends int
}

func (r *taskMapEdgeRowsFixture) Next() bool { return r.scans < len(r.rows) }

func (r *taskMapEdgeRowsFixture) Scan(dest ...any) error {
	r.scans++
	if r.scanErr != nil && r.scans == r.scanErrAt {
		return r.scanErr
	}
	for i, value := range r.rows[r.scans-1] {
		switch target := dest[i].(type) {
		case *string:
			*target = value.(string)
		case *sql.NullString:
			if err := target.Scan(value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *taskMapEdgeRowsFixture) Err() error {
	r.errs++
	return r.rowsErr
}

func (r *taskMapEdgeRowsFixture) Close() error {
	r.ends++
	return r.closeErr
}

// The edge read returns every edge and target it scanned, or, after any
// error, neither (component-web-task-surfaces rule 3).
func TestTaskMapEdgeRows(t *testing.T) {
	rows := [][5]any{
		{"a", "b", "b", "Blocker", "running"},
		{"a", "gone", nil, nil, nil},
		{"c", "b", "b", "Blocker", "running"},
	}
	good := func(t *testing.T) {
		t.Helper()
		fixture := &taskMapEdgeRowsFixture{rows: rows}
		edges, targets, err := readTaskMapEdges(fixture, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string][]string{"a": {"b", "gone"}, "c": {"b"}}; !reflect.DeepEqual(edges, want) {
			t.Fatalf("edges=%v want %v", edges, want)
		}
		if want := map[string]store.TaskHead{"b": {ID: "b", Title: "Blocker", State: core.TaskRunning}}; !reflect.DeepEqual(targets, want) {
			t.Fatalf("targets=%v want %v", targets, want)
		}
		if fixture.ends != 1 {
			t.Fatalf("closed %d times", fixture.ends)
		}
	}
	refused := func(t *testing.T, edges map[string][]string, targets map[string]store.TaskHead, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("error=%v want %v", err, want)
		}
		if edges != nil || targets != nil {
			t.Fatalf("a failed read returned edges=%v targets=%v", edges, targets)
		}
	}
	t.Run("query", func(t *testing.T) {
		good(t)
		want := errors.New("query failed")
		fixture := &taskMapEdgeRowsFixture{rows: rows}
		edges, targets, err := readTaskMapEdges(fixture, want)
		refused(t, edges, targets, err, want)
		if fixture.scans != 0 {
			t.Fatalf("scanned %d rows of a failed query", fixture.scans)
		}
	})
	t.Run("scan", func(t *testing.T) {
		good(t)
		want := errors.New("scan failed")
		fixture := &taskMapEdgeRowsFixture{rows: rows, scanErrAt: 2, scanErr: want}
		edges, targets, err := readTaskMapEdges(fixture, nil)
		if fixture.scans != 2 || fixture.ends != 1 {
			t.Fatalf("scans=%d closes=%d, want the failing second scan and one close", fixture.scans, fixture.ends)
		}
		refused(t, edges, targets, err, want)
	})
	t.Run("err", func(t *testing.T) {
		good(t)
		want := errors.New("iteration failed")
		fixture := &taskMapEdgeRowsFixture{rows: rows[:1], rowsErr: want}
		edges, targets, err := readTaskMapEdges(fixture, nil)
		if fixture.scans != 1 || fixture.errs != 1 || fixture.ends != 1 {
			t.Fatalf("scans=%d errs=%d closes=%d, want one of each", fixture.scans, fixture.errs, fixture.ends)
		}
		refused(t, edges, targets, err, want)
	})
	t.Run("close", func(t *testing.T) {
		good(t)
		want := errors.New("close failed")
		fixture := &taskMapEdgeRowsFixture{rows: rows[:1], closeErr: want}
		edges, targets, err := readTaskMapEdges(fixture, nil)
		if fixture.scans != 1 || fixture.errs != 1 || fixture.ends != 1 {
			t.Fatalf("scans=%d errs=%d closes=%d, want one of each", fixture.scans, fixture.errs, fixture.ends)
		}
		refused(t, edges, targets, err, want)
	})
	t.Run("the join matches the workspace and the task ID together", func(t *testing.T) {
		const join = "LEFT JOIN tasks target ON target.workspace_id=edge.workspace_id AND target.id=edge.depends_on_task_id\n"
		if !strings.Contains(taskMapEdgesSQL, join) {
			t.Fatalf("the edge query does not scope its join: %s", taskMapEdgesSQL)
		}
	})
}
