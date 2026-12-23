package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// monitorPageConnector answers the statements of a monitor status read with
// no server. answer gives each statement its columns and rows, or an error,
// and the connector records every statement with its arguments.
type monitorPageConnector struct {
	mu         sync.Mutex
	answer     func(query string) (columns []string, rows [][]driver.Value, err error)
	iteration  func(query string) error
	statements []monitorPageStatement
}

type monitorPageStatement struct {
	query string
	args  []any
	label string
}

func (c *monitorPageConnector) Connect(context.Context) (driver.Conn, error) {
	return &monitorPageConn{connector: c}, nil
}
func (c *monitorPageConnector) Driver() driver.Driver { return scriptedDriver{} }

func (c *monitorPageConnector) recorded() []monitorPageStatement {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.statements)
}

type monitorPageConn struct{ connector *monitorPageConnector }

func (*monitorPageConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*monitorPageConn) Close() error                        { return nil }
func (*monitorPageConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (*monitorPageConn) CheckNamedValue(*driver.NamedValue) error {
	return nil
}

func (c *monitorPageConn) QueryContext(ctx context.Context, query string, named []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := make([]any, 0, len(named))
	for _, value := range named {
		args = append(args, value.Value)
	}
	c.connector.mu.Lock()
	c.connector.statements = append(c.connector.statements, monitorPageStatement{query: query, args: args, label: dbmetrics.ReadLabel(ctx)})
	answer, iteration := c.connector.answer, c.connector.iteration
	c.connector.mu.Unlock()
	columns, rows, err := answer(query)
	if err != nil {
		return nil, err
	}
	var failure error
	if iteration != nil {
		failure = iteration(query)
	}
	return &monitorPageRows{columns: columns, rows: rows, failure: failure}, nil
}

type monitorPageRows struct {
	columns []string
	rows    [][]driver.Value
	failure error
}

func (r *monitorPageRows) Columns() []string { return r.columns }
func (*monitorPageRows) Close() error        { return nil }
func (r *monitorPageRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		if r.failure != nil {
			return r.failure
		}
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

// monitorPageNow is the clock of the page reads. The oldest of the 6 open drift
// records that monitorPageAnswers counts was detected 6 hours earlier.
var monitorPageNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

const (
	monitorDriftCountSQL = "SELECT COUNT(*),MIN(detected_at) FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL"
	monitorDriftPageSQL  = "SELECT " + driftColumns + " FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL ORDER BY detected_at,id LIMIT ? OFFSET ?"
)

// monitorPageAnswers serves a workspace with 9 observations, 7 activity rows,
// and 6 open drift records: the counts, and for each page statement the rows
// its limit and offset select. activityPayload is the payload_json of each
// served activity row.
func monitorPageAnswers(activityPayload string) func(string) ([]string, [][]driver.Value, error) {
	at := monitorPageNow
	return func(query string) ([]string, [][]driver.Value, error) {
		switch {
		case strings.Contains(query, "COUNT(*),MIN(detected_at) FROM repository_drift"):
			return []string{"count", "oldest"}, [][]driver.Value{{int64(6), at.Add(-6 * time.Hour)}}, nil
		case strings.Contains(query, "COUNT(*),MAX(detected_at) FROM repository_drift"):
			return []string{"count", "newest"}, [][]driver.Value{{int64(6), at.Add(-time.Hour)}}, nil
		case strings.Contains(query, "FROM repository_drift"):
			// The page at limit 2 and offset 3: the fourth and fifth oldest.
			columns := strings.Fields("id repository kind source_url commit_sha requirement_id system_design_id system_design_version causal_event_id matching_paths task_id detected_at resolved_at outcome")
			rows := [][]driver.Value{}
			for _, index := range []int{3, 4} {
				rows = append(rows, []driver.Value{fmt.Sprintf("drift-%d", index), "conveyor", "direct_push", "https://example.test/drift", "sha", "", "", int64(0), int64(0), []byte(`["a.go"]`), "task", at.Add(time.Duration(index-6) * time.Hour), nil, ""})
			}
			return columns, rows, nil
		case strings.Contains(query, "COUNT(*) FROM monitor_observations"):
			return []string{"count"}, [][]driver.Value{{int64(9)}}, nil
		case strings.Contains(query, "COUNT(*) FROM monitor_activity"):
			return []string{"count"}, [][]driver.Value{{int64(7)}}, nil
		case strings.Contains(query, "FROM monitor_activity"):
			// The page at limit 2 and offset 3: ids 4 and 3 of 1 to 7.
			rows := [][]driver.Value{}
			for _, id := range []int64{4, 3} {
				rows = append(rows, []driver.Value{id, "monitor.observed", []byte(activityPayload), at})
			}
			return []string{"id", "kind", "payload_json", "at"}, rows, nil
		case strings.Contains(query, "FROM monitor_observations"):
			columns := strings.Fields("repository kind occurrence_id source_url commit_sha pull_request_number check_run_id requirement_id changed_paths causal_event_id observed_at context_json hint_context_json task_id task_outcome state deduplicated_count forge_error_category last_error created_at updated_at")
			rows := [][]driver.Value{}
			for _, index := range []int{5, 4} {
				occurrence := fmt.Sprintf("commit-%d", index)
				rows = append(rows, []driver.Value{"conveyor", "direct_push", occurrence, "https://example.test/" + occurrence, occurrence, int64(0), int64(0), "", []byte(`["a.go"]`), int64(0), at, []byte(`{}`), []byte(`null`), "", "", "observed", int64(0), "", "", at, at})
			}
			return columns, rows, nil
		}
		// Repository rows: none.
		return []string{"value"}, nil, nil
	}
}

func monitorPageStore(t *testing.T, connector *monitorPageConnector) (*Store, context.Context) {
	t.Helper()
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	return &Store{db: db}, store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
}

// TestMonitorStatusPageStatements proves the SingleStore page read issues one
// workspace-scoped COUNT(*) and one parameterized newest-first LIMIT/OFFSET
// SELECT per history, never an unbounded history read, and decodes only the
// rows the page statement returns. Open drift takes the same two statements,
// the whole count with the oldest time first and then one page, oldest first,
// and each runs once under the label of the outermost read
// (component-monitor-drift; component-persistence; DEC-197).
func TestMonitorStatusPageStatements(t *testing.T) {
	connector := &monitorPageConnector{answer: monitorPageAnswers(`{"index":1}`)}
	st, ctx := monitorPageStore(t, connector)
	status, err := st.MonitorStatusPage(ctx, true, monitorPageNow, monitor.StatusPageQuery{Limit: 2, Offset: 3})
	if err != nil {
		t.Fatal(err)
	}
	if status.DriftCount != 6 || status.OldestDriftAge != 6*time.Hour || len(status.Drift) != 2 ||
		status.Drift[0].ID != "drift-3" || status.Drift[1].ID != "drift-4" || !slices.Equal(status.Drift[0].MatchingPaths, []string{"a.go"}) {
		t.Fatalf("drift count=%d oldest=%s rows=%+v", status.DriftCount, status.OldestDriftAge, status.Drift)
	}
	if *status.ObservationsTotal != 9 || *status.ActivityTotal != 7 || len(status.Observations) != 2 || len(status.Activity) != 2 ||
		status.Observations[0].OccurrenceID != "commit-5" || status.Activity[0].ID != 4 || status.Activity[0].Payload["index"] != float64(1) {
		t.Fatalf("status=%+v", status)
	}
	want := map[string]struct {
		query string
		args  []any
	}{
		"observation count": {"SELECT COUNT(*) FROM monitor_observations WHERE workspace_id=?", []any{"demo"}},
		"activity count":    {"SELECT COUNT(*) FROM monitor_activity WHERE workspace_id=?", []any{"demo"}},
		"observation page":  {"SELECT " + observationColumns + " FROM monitor_observations WHERE workspace_id=? ORDER BY created_at DESC,BINARY identity DESC LIMIT ? OFFSET ?", []any{"demo", int64(2), int64(3)}},
		"activity page":     {"SELECT id,kind,payload_json,at FROM monitor_activity WHERE workspace_id=? ORDER BY at DESC,id DESC LIMIT ? OFFSET ?", []any{"demo", int64(2), int64(3)}},
	}
	history := 0
	for _, statement := range connector.recorded() {
		if !strings.Contains(statement.query, "FROM monitor_observations") && !strings.Contains(statement.query, "FROM monitor_activity") {
			continue
		}
		history++
		found := false
		for name, expected := range want {
			if statement.query == expected.query {
				if fmt.Sprint(statement.args) != fmt.Sprint(expected.args) {
					t.Fatalf("%s args=%v, want %v", name, statement.args, expected.args)
				}
				delete(want, name)
				found = true
			}
		}
		if !found {
			t.Fatalf("unexpected history statement: %s", statement.query)
		}
	}
	if history != 4 || len(want) != 0 {
		t.Fatalf("history statements=%d, missing %v", history, want)
	}
	requireDrift := func(name string, statements []monitorPageStatement, label string) {
		t.Helper()
		var drift []monitorPageStatement
		for _, statement := range statements {
			if strings.Contains(statement.query, "repository_drift") {
				drift = append(drift, statement)
			}
		}
		wantDrift := []monitorPageStatement{
			{query: monitorDriftCountSQL, args: []any{"demo"}, label: label},
			{query: monitorDriftPageSQL, args: []any{"demo", int64(2), int64(3)}, label: label},
		}
		if fmt.Sprintf("%#v", drift) != fmt.Sprintf("%#v", wantDrift) {
			t.Fatalf("%s drift statements\n got %#v\nwant %#v", name, drift, wantDrift)
		}
	}
	requireDrift("page read", connector.recorded(), "MonitorStatusPage")

	// An outer read keeps its own label on both statements.
	outer := &monitorPageConnector{answer: monitorPageAnswers(`{"index":1}`)}
	st, ctx = monitorPageStore(t, outer)
	if _, err = st.MonitorStatusPage(dbmetrics.WithReadLabel(ctx, "OuterRead"), true, monitorPageNow, monitor.StatusPageQuery{Limit: 2, Offset: 3}); err != nil {
		t.Fatal(err)
	}
	requireDrift("labelled read", outer.recorded(), "OuterRead")
}

// TestMonitorStatusPageFailures proves a failed count or page statement, a
// failed row iteration, a drift row that does not scan after a valid one, and
// a selected activity payload that does not decode each fail the page read
// with no status. The same read then succeeds without the failure. Driver text
// never crosses the store boundary (DEC-197; component-persistence).
func TestMonitorStatusPageFailures(t *testing.T) {
	for _, failure := range []struct {
		name      string
		statement string
		iteration bool
		badRow    bool
		payload   string
		generic   bool
	}{
		{name: "observation count statement", statement: "COUNT(*) FROM monitor_observations", generic: true},
		{name: "activity count statement", statement: "COUNT(*) FROM monitor_activity", generic: true},
		{name: "observation page statement", statement: "BINARY identity DESC LIMIT", generic: true},
		{name: "activity page statement", statement: "at DESC,id DESC LIMIT", generic: true},
		{name: "observation page iteration", statement: "BINARY identity DESC LIMIT", iteration: true, generic: true},
		{name: "activity page iteration", statement: "at DESC,id DESC LIMIT", iteration: true, generic: true},
		{name: "selected activity payload", payload: `{"index":`},
		{name: "drift count statement", statement: "COUNT(*),MIN(detected_at) FROM repository_drift", generic: true},
		{name: "drift page statement", statement: "ORDER BY detected_at,id LIMIT", generic: true},
		{name: "drift page iteration", statement: "ORDER BY detected_at,id LIMIT", iteration: true, generic: true},
		{name: "drift page scan", statement: "ORDER BY detected_at,id LIMIT", badRow: true},
	} {
		t.Run(failure.name, func(t *testing.T) {
			captureLog(t)
			payload := `{"index":1}`
			if failure.payload != "" {
				payload = failure.payload
			}
			answers := monitorPageAnswers(payload)
			hits := 0
			connector := &monitorPageConnector{answer: answers}
			if failure.statement != "" && !failure.iteration {
				connector.answer = func(query string) ([]string, [][]driver.Value, error) {
					columns, rows, err := answers(query)
					if !strings.Contains(query, failure.statement) {
						return columns, rows, err
					}
					hits++
					if failure.badRow {
						// The first row stays valid; the second has no detected_at.
						rows[1][11] = nil
						return columns, rows, nil
					}
					return nil, nil, injectedDriverError
				}
			}
			if failure.iteration {
				connector.iteration = func(query string) error {
					if strings.Contains(query, failure.statement) {
						hits++
						return injectedDriverError
					}
					return nil
				}
			}
			st, ctx := monitorPageStore(t, connector)
			status, err := st.MonitorStatusPage(ctx, true, monitorPageNow, monitor.StatusPageQuery{Limit: 2, Offset: 3})
			if err == nil || !reflect.DeepEqual(status, monitor.Status{}) {
				t.Fatalf("err=%v, want an error and no status; status=%+v", err, status)
			}
			if failure.statement != "" && hits != 1 {
				t.Fatalf("the failure at %q was hit %d times, want once", failure.statement, hits)
			}
			if failure.generic {
				requireGenericBackendError(t, err)
			}
			restored, ctx := monitorPageStore(t, &monitorPageConnector{answer: monitorPageAnswers(`{"index":1}`)})
			if status, err = restored.MonitorStatusPage(ctx, true, monitorPageNow, monitor.StatusPageQuery{Limit: 2, Offset: 3}); err != nil || len(status.Drift) != 2 || status.DriftCount != 6 {
				t.Fatalf("read without the failure: drift=%d count=%d err=%v", len(status.Drift), status.DriftCount, err)
			}
		})
	}
	// A page outside the bounds reaches no statement.
	connector := &monitorPageConnector{answer: monitorPageAnswers(`{}`)}
	st, ctx := monitorPageStore(t, connector)
	if _, err := st.MonitorStatusPage(ctx, true, time.Now(), monitor.StatusPageQuery{Limit: 0}); err == nil || len(connector.recorded()) != 0 {
		t.Fatalf("an invalid page err=%v statements=%d", err, len(connector.recorded()))
	}
}
