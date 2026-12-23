package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// The adapter retains the pre-optimization read path for serialized HTTP parity.
// It deliberately performs the old identity lookup followed by point reads.
type legacyMonitorReads struct {
	*Store
	now time.Time
}

func (s *legacyMonitorReads) ListUnresolvedDrift(ctx context.Context) ([]monitor.Drift, error) {
	status, err := s.MonitorStatus(ctx, true, s.now)
	return status.Drift, err
}

// ListRequirementPageDrift keeps the old requirement read: the whole
// workspace's unresolved drift, filtered outside the database.
func (s *legacyMonitorReads) ListRequirementPageDrift(ctx context.Context, requirementIDs, taskIDs []string) ([]monitor.Drift, error) {
	unresolved, err := s.ListUnresolvedDrift(ctx)
	return slices.DeleteFunc(unresolved, func(drift monitor.Drift) bool {
		return !slices.Contains(requirementIDs, drift.RequirementID) && !slices.Contains(taskIDs, drift.TaskID)
	}), err
}

func TestMonitorReadsBoundedAndHTTPParityIntegration(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	recorder := &queryRecorder{}
	cfg.ConnConfig.Tracer = recorder
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = Migrate(store.WithActor(t.Context(), store.SystemActor()), pool); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	ws := "monitor-reads-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Monitor reads"}, core.RequirementVersion{Content: "# Monitor reads", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Preserve drift signals."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	design, dv, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-" + core.NewTaskID(), Title: "Monitor reads", Category: "Component design"}, core.SystemDesignVersion{Content: "# Monitor reads\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, dv.Version); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 500; i++ {
		observation := monitor.Observation{WorkspaceID: ws, Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: fmt.Sprintf("commit-%03d", i), SourceURL: "https://example.test/commit", CommitSHA: fmt.Sprintf("sha-%03d", i), ObservedAt: now.Add(time.Duration(i) * time.Second), ChangedPaths: []string{"internal/example.go"}, Context: map[string]string{"index": fmt.Sprint(i), "detail": "fixture context"}}
		if i%2 == 0 {
			observation.Hints = &monitor.HintContext{}
		}
		if _, _, err = st.Observe(ctx, observation); err != nil {
			t.Fatal(err)
		}
		// Distinct times make parity independent of the old unspecified tie order.
		if _, err = pool.Exec(ctx, `UPDATE monitor_observations SET created_at=$3 WHERE workspace_id=$1 AND identity=$2`, ws, observation.Identity(), now.Add(time.Duration(i)*time.Microsecond)); err != nil {
			t.Fatal(err)
		}
		if i < 21 {
			task := phase61Task(ws, "monitor-read-"+core.NewTaskID(), core.TaskRunning, "")
			if err = st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if _, err = st.LinkTask(ctx, observation.Identity(), task.ID, "created"); err != nil {
				t.Fatal(err)
			}
			drift := monitor.Drift{ID: fmt.Sprintf("drift-%03d", i), WorkspaceID: ws, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: observation.SourceURL, CommitSHA: observation.CommitSHA, RequirementID: requirement.ID, SystemDesignID: design.ID, SystemDesignVersion: dv.Version, MatchingPaths: observation.ChangedPaths, TaskID: task.ID, DetectedAt: now.Add(-time.Duration(i+1) * time.Minute)}
			if _, _, err = st.RecordDrift(ctx, drift); err != nil {
				t.Fatal(err)
			}
			if i == 20 {
				if _, err = st.ResolveDrift(ctx, drift.ID, "change_reverted", ""); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err = st.RecordMonitorSuccess(ctx, "conveyor", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err = st.RecordMonitorFailure(ctx, "conveyor", "forge_status", "fixture error", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err = st.AuditMonitor(ctx, "monitor.retry", map[string]any{"attempt": 1}); err != nil {
		t.Fatal(err)
	}
	legacy := &legacyMonitorReads{Store: st, now: now}
	server := httpapi.NewServer(st)
	server.Credentials = nil
	server.Workspace, server.BearerToken = ws, "token"
	read := func(path string, backend monitor.Store) []byte {
		t.Helper()
		server.Monitor = &monitor.Service{Store: backend, Enabled: true, Now: func() time.Time { return now }}
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		return response.Body.Bytes()
	}
	// The document routes keep byte parity with the legacy read path and read
	// no monitor history.
	for _, path := range []string{"/v1/requirements/" + requirement.ID, "/v1/system-designs/" + design.ID} {
		before := read(path, legacy)
		recorder.reset()
		after := read(path, st)
		if !bytes.Equal(before, after) {
			t.Fatalf("%s serialized output changed\nbefore=%s\nafter=%s", path, before, after)
		}
		counts := monitorTableQueries(recorder.snapshot())
		if counts["repository_drift"] != 1 || counts["monitor_observations"] != 0 || counts["monitor_activity"] != 0 || counts["monitor_status"] != 0 {
			t.Fatalf("%s query counts=%v", path, counts)
		}
		t.Logf("500 observations, 20 unresolved drift: %s monitor queries=%v; serialized response byte-identical", path, counts)
	}

	// GET /v1/monitor reads one count and one bounded page per history, and for
	// the open drift one whole count with the oldest time and then one bounded
	// page (component-monitor-drift; DEC-197).
	recorder.reset()
	body := read("/v1/monitor?limit=50&offset=7", st)
	queries := recorder.snapshot()
	counts := monitorTableQueries(queries)
	if counts["monitor_observations"] != 2 || counts["monitor_activity"] != 2 || counts["monitor_status"] != 1 {
		t.Fatalf("status query counts=%v", counts)
	}
	for _, table := range []string{"monitor_observations", "monitor_activity"} {
		var counted, paged int
		for _, query := range queries {
			if !strings.Contains(query, "FROM "+table) {
				continue
			}
			switch {
			case strings.Contains(query, "count(*) FROM "+table) && !strings.Contains(query, "payload_json") && !strings.Contains(query, "context_json"):
				counted++
			case strings.Contains(query, "DESC LIMIT $2 OFFSET $3"):
				paged++
			default:
				t.Fatalf("%s read without a count or a page: %s", table, query)
			}
		}
		if counted != 1 || paged != 1 {
			t.Fatalf("%s counts=%d pages=%d, want one of each", table, counted, paged)
		}
	}
	var driftReads []string
	for _, query := range queries {
		if strings.Contains(query, "repository_drift") {
			driftReads = append(driftReads, query)
		}
	}
	if want := []string{driftCountSQL, driftPageSQL}; !slices.Equal(driftReads, want) {
		t.Fatalf("drift reads=%q, want %q", driftReads, want)
	}
	var status monitor.Status
	if err = json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Observations) != 50 || status.ObservationsTotal == nil || *status.ObservationsTotal != 500 ||
		len(status.Activity) != 0 || status.ActivityTotal == nil || *status.ActivityTotal != 1 {
		t.Fatalf("status page observations=%d/%v activity=%d/%v", len(status.Observations), status.ObservationsTotal, len(status.Activity), status.ActivityTotal)
	}
	if status.Observations[0].OccurrenceID != "commit-492" || status.Observations[49].OccurrenceID != "commit-443" {
		t.Fatalf("status page runs %s..%s, want commit-492..commit-443", status.Observations[0].OccurrenceID, status.Observations[49].OccurrenceID)
	}
	// drift-019 is the oldest record, so offset 7 of the oldest-first list
	// starts at drift-012 and the page ends with the newest, drift-000.
	var driftIDs, wantDriftIDs []string
	for _, record := range status.Drift {
		driftIDs = append(driftIDs, record.ID)
	}
	for i := 12; i >= 0; i-- {
		wantDriftIDs = append(wantDriftIDs, fmt.Sprintf("drift-%03d", i))
	}
	if !slices.Equal(driftIDs, wantDriftIDs) || status.DriftCount != 20 || status.OldestDriftAge != 20*time.Minute || status.CurrentError != "fixture error" {
		t.Fatalf("status drift page or health: drift=%v count=%d age=%s error=%q, want %v", driftIDs, status.DriftCount, status.OldestDriftAge, status.CurrentError, wantDriftIDs)
	}
	t.Logf("500 observations, 20 unresolved drift: /v1/monitor monitor queries=%v", counts)

	// Activity rows with one time sort by numeric id across a digit boundary,
	// newest first. The tied time is later than the audit row's real clock
	// time, and the explicit ids are removed before the pool closes.
	tiedAt := time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)
	defer func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM monitor_activity WHERE workspace_id=$1 AND id IN (8999999999,9000000000,10000000000)`, ws)
	}()
	for _, id := range []int64{9000000000, 10000000000, 8999999999} {
		if _, err = pool.Exec(ctx, `INSERT INTO monitor_activity (id,workspace_id,kind,payload_json,at) VALUES ($1,$2,'monitor.retry','{"tied":true}',$3)`, id, ws, tiedAt); err != nil {
			t.Fatal(err)
		}
	}
	tied, err := st.MonitorStatusPage(ctx, true, now, monitor.StatusPageQuery{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if *tied.ActivityTotal != 4 || len(tied.Activity) != 2 || tied.Activity[0].ID != 9000000000 || tied.Activity[1].ID != 8999999999 || tied.Activity[0].Payload["tied"] != true {
		t.Fatalf("tied activity page=%+v total=%d", tied.Activity, *tied.ActivityTotal)
	}

	// A failed statement on any history read fails the page with no status,
	// never a partial one.
	failing := &failingQueryTracer{}
	failingConfig := cfg.Copy()
	failingConfig.ConnConfig.Tracer = failing
	failingPool, err := pgxpool.NewWithConfig(t.Context(), failingConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer failingPool.Close()
	failingStore := newStore(failingPool)
	for _, fragment := range []string{"count(*) FROM monitor_activity", "FROM monitor_activity\nWHERE workspace_id=$1 ORDER BY at DESC", "count(*) FROM monitor_observations", "identity COLLATE \"C\" DESC LIMIT"} {
		failing.fail(fragment)
		got, err := failingStore.MonitorStatusPage(ctx, true, now, monitor.StatusPageQuery{Limit: 50})
		if err == nil || got.WorkspaceID != "" || got.Observations != nil || got.Activity != nil || got.Drift != nil {
			t.Fatalf("failure at %q returned workspace=%q observations=%d err=%v", fragment, got.WorkspaceID, len(got.Observations), err)
		}
		if !failing.matched() {
			t.Fatalf("no statement matched %q", fragment)
		}
	}
	failing.fail("")
	if _, err = failingStore.MonitorStatusPage(ctx, true, now, monitor.StatusPageQuery{Limit: 50}); err != nil {
		t.Fatalf("read after the failures: %v", err)
	}

	// The drift statements carry exact arguments and one label each, and a
	// failed statement, scan, or iteration after a valid row fails the page
	// with no status. The same querier then serves the whole page again.
	querier := &driftPagePGQuerier{boundaryQuerier: pool}
	drifting := newStore(pool)
	drifting.boundary = boundaryDB{q: querier}
	page := monitor.StatusPageQuery{Limit: 50, Offset: 7}
	requireDriftPage := func(name string, readCtx context.Context, label string) {
		t.Helper()
		querier.reset("")
		got, err := drifting.MonitorStatusPage(readCtx, true, now, page)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got.Drift) != 13 || got.DriftCount != 20 || got.OldestDriftAge != 20*time.Minute {
			t.Fatalf("%s: drift=%d count=%d oldest=%s", name, len(got.Drift), got.DriftCount, got.OldestDriftAge)
		}
		want := []driftPagePGStatement{{driftCountSQL, []any{ws}, label}, {driftPageSQL, []any{ws, 50, 7}, label}}
		if fmt.Sprintf("%#v", querier.statements) != fmt.Sprintf("%#v", want) {
			t.Fatalf("%s: drift statements\n got %#v\nwant %#v", name, querier.statements, want)
		}
	}
	requireDriftPage("page read", ctx, "MonitorStatusPage")
	requireDriftPage("labelled read", dbmetrics.WithReadLabel(ctx, "OuterRead"), "OuterRead")
	for _, failure := range []struct {
		name        string
		hits, valid int
	}{{"count", 1, 0}, {"page", 1, 0}, {"scan", 1, 1}, {"iteration", 1, 1}} {
		querier.reset(failure.name)
		got, err := drifting.MonitorStatusPage(ctx, true, now, page)
		if err == nil || !reflect.DeepEqual(got, monitor.Status{}) {
			t.Fatalf("failed drift %s returned status=%+v err=%v", failure.name, got, err)
		}
		if querier.hits != failure.hits || querier.valid != failure.valid {
			t.Fatalf("failed drift %s hits=%d after %d valid rows, want %d after %d", failure.name, querier.hits, querier.valid, failure.hits, failure.valid)
		}
		requireDriftPage("read after a failed drift "+failure.name, ctx, "MonitorStatusPage")
	}
}

const (
	driftCountSQL = "SELECT COUNT(*),MIN(detected_at) FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL"
	driftPageSQL  = "SELECT " + driftColumns + " FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL ORDER BY detected_at,id LIMIT $2 OFFSET $3"
)

// driftPagePGQuerier records the drift statements of a status page in order,
// with their arguments and read labels, and injects one named failure: the
// count or page statement, or the scan or iteration after one valid row.
type driftPagePGQuerier struct {
	boundaryQuerier
	failure     string
	hits, valid int
	statements  []driftPagePGStatement
}

type driftPagePGStatement struct {
	query string
	args  []any
	label string
}

var errDriftPagePG = errors.New("injected drift page failure")

func (q *driftPagePGQuerier) reset(failure string) {
	q.failure, q.hits, q.valid, q.statements = failure, 0, 0, nil
}

func (q *driftPagePGQuerier) record(ctx context.Context, query string, args []any) bool {
	if !strings.Contains(query, "repository_drift") {
		return false
	}
	q.statements = append(q.statements, driftPagePGStatement{query, args, dbmetrics.ReadLabel(ctx)})
	return true
}

func (q *driftPagePGQuerier) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if q.record(ctx, query, args) && q.failure == "count" {
		q.hits++
		return driftPagePGFailedRow{}
	}
	return q.boundaryQuerier.QueryRow(ctx, query, args...)
}

func (q *driftPagePGQuerier) Query(ctx context.Context, query string, args ...any) (pgx.Rows, error) {
	drift := q.record(ctx, query, args)
	if drift && q.failure == "page" {
		q.hits++
		return nil, errDriftPagePG
	}
	rows, err := q.boundaryQuerier.Query(ctx, query, args...)
	if err != nil || !drift {
		return rows, err
	}
	return &driftPagePGRows{Rows: rows, querier: q}, nil
}

type driftPagePGFailedRow struct{}

func (driftPagePGFailedRow) Scan(...any) error { return errDriftPagePG }

type driftPagePGRows struct {
	pgx.Rows
	querier *driftPagePGQuerier
	failed  bool
}

func (r *driftPagePGRows) Next() bool {
	if r.querier.failure == "iteration" && r.querier.valid == 1 {
		r.querier.hits++
		r.failed = true
		r.Rows.Close()
		return false
	}
	return r.Rows.Next()
}

func (r *driftPagePGRows) Scan(dest ...any) error {
	if r.querier.failure == "scan" && r.querier.valid == 1 && r.querier.hits == 0 {
		r.querier.hits++
		return errDriftPagePG
	}
	err := r.Rows.Scan(dest...)
	if err == nil {
		r.querier.valid++
	}
	return err
}

func (r *driftPagePGRows) Err() error {
	if r.failed {
		return errDriftPagePG
	}
	return r.Rows.Err()
}

// failingQueryTracer cancels the context of each query whose SQL holds the
// fragment, so that statement fails as a lost connection would.
type failingQueryTracer struct {
	mu       sync.Mutex
	fragment string
	hits     int
}

func (f *failingQueryTracer) fail(fragment string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fragment, f.hits = fragment, 0
}

func (f *failingQueryTracer) matched() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits > 0
}

func (f *failingQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fragment == "" || !strings.Contains(data.SQL, f.fragment) {
		return ctx
	}
	f.hits++
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	return canceled
}

func (*failingQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// monitorTableQueries counts the recorded queries that read each monitor table.
func monitorTableQueries(queries []string) map[string]int {
	counts := map[string]int{}
	for _, query := range queries {
		for _, table := range []string{"monitor_status", "monitor_activity", "monitor_observations", "repository_drift"} {
			if strings.Contains(query, "FROM "+table) {
				counts[table]++
			}
		}
	}
	return counts
}

func (s *legacyMonitorReads) MonitorStatus(ctx context.Context, enabled bool, now time.Time) (monitor.Status, error) {
	status := monitor.Status{WorkspaceID: workspace(ctx), Enabled: enabled}
	statusRows, err := s.pool.Query(ctx, `
SELECT repository,last_successful_at,current_error,forge_error_category,backoff_until
FROM monitor_status WHERE workspace_id=$1`, workspace(ctx))
	if err != nil {
		return monitor.Status{}, err
	}
	var repositories []monitor.RepositoryStatus
	for statusRows.Next() {
		var row monitor.RepositoryStatus
		var lastSuccess, backoff *time.Time
		if err = statusRows.Scan(&row.Repository, &lastSuccess, &row.CurrentError, &row.ForgeErrorCategory, &backoff); err != nil {
			statusRows.Close()
			return monitor.Status{}, err
		}
		if lastSuccess != nil {
			row.LastSuccessfulAt = *lastSuccess
		}
		if backoff != nil {
			row.BackoffUntil = *backoff
		}
		repositories = append(repositories, row)
	}
	if err = statusRows.Err(); err != nil {
		statusRows.Close()
		return monitor.Status{}, err
	}
	statusRows.Close()
	status.SetRepositories(repositories)
	activityRows, err := s.pool.Query(ctx, `
SELECT id,kind,payload_json,at FROM monitor_activity
WHERE workspace_id=$1 ORDER BY at,id`, workspace(ctx))
	if err != nil {
		return monitor.Status{}, err
	}
	for activityRows.Next() {
		var activity monitor.Activity
		var payload []byte
		activity.WorkspaceID = workspace(ctx)
		if err = activityRows.Scan(&activity.ID, &activity.Kind, &payload, &activity.At); err != nil {
			activityRows.Close()
			return monitor.Status{}, err
		}
		_ = json.Unmarshal(payload, &activity.Payload)
		status.Activity = append(status.Activity, activity)
	}
	if err = activityRows.Err(); err != nil {
		activityRows.Close()
		return monitor.Status{}, err
	}
	activityRows.Close()
	rows, err := s.pool.Query(ctx, `
SELECT identity FROM monitor_observations WHERE workspace_id=$1 ORDER BY created_at`, workspace(ctx))
	if err != nil {
		return monitor.Status{}, err
	}
	for rows.Next() {
		var identity string
		if err = rows.Scan(&identity); err != nil {
			rows.Close()
			return monitor.Status{}, err
		}
		record, getErr := s.getObservation(ctx, identity)
		if getErr != nil {
			rows.Close()
			return monitor.Status{}, getErr
		}
		status.Observations = append(status.Observations, record)
	}
	rows.Close()
	driftRows, err := s.pool.Query(ctx, `
SELECT id FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL ORDER BY detected_at`, workspace(ctx))
	if err != nil {
		return monitor.Status{}, err
	}
	defer driftRows.Close()
	for driftRows.Next() {
		var id string
		if err = driftRows.Scan(&id); err != nil {
			return monitor.Status{}, err
		}
		drift, getErr := s.getDrift(ctx, id)
		if getErr != nil {
			return monitor.Status{}, getErr
		}
		status.Drift = append(status.Drift, drift)
		status.DriftCount++
		if age := now.Sub(drift.DetectedAt); age > status.OldestDriftAge {
			status.OldestDriftAge = age
		}
	}
	return status, driftRows.Err()
}
