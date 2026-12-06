package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

	// GET /v1/monitor reads one count and one bounded page per history, and
	// still every unresolved drift record (component-monitor-drift; DEC-105(4)).
	recorder.reset()
	body := read("/v1/monitor?limit=50&offset=7", st)
	queries := recorder.snapshot()
	counts := monitorTableQueries(queries)
	if counts["monitor_observations"] != 2 || counts["monitor_activity"] != 2 || counts["repository_drift"] != 1 || counts["monitor_status"] != 1 {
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
	if len(status.Drift) != 20 || status.DriftCount != 20 || status.OldestDriftAge != 20*time.Minute || status.CurrentError != "fixture error" {
		t.Fatalf("status fixture drift or health changed: drift=%d count=%d age=%s error=%q", len(status.Drift), status.DriftCount, status.OldestDriftAge, status.CurrentError)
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
