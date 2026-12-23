package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestMonitorIndependentIntegration(t *testing.T) {
	s, ctx, _ := ownedIdentityFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	o := monitor.Observation{WorkspaceID: "identity-fixture", Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: "fixture-sha", SourceURL: "https://example.test/commit", CommitSHA: "fixture-sha", ObservedAt: now, ChangedPaths: []string{"owned.go"}}
	r, fresh, err := s.Observe(ctx, o)
	if err != nil || !fresh || r.State != "observed" {
		t.Fatalf("observe fresh=%v err=%v", fresh, err)
	}
	o.CausalEventID = 42
	r, fresh, err = s.Observe(ctx, o)
	if err != nil || fresh || r.DeduplicatedCount != 1 || r.CausalEventID != 42 {
		t.Fatal("observation did not deduplicate")
	}
	if err = s.RecordMonitorFailure(ctx, "conveyor", "forge_status", "fixture failure", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	status, err := s.MonitorStatus(ctx, true, now)
	if err != nil || status.CurrentError != "fixture failure" || len(status.Observations) != 1 {
		t.Fatal("monitor failure missing")
	}
	if err = s.RecordMonitorSuccess(ctx, "conveyor", now); err != nil {
		t.Fatal(err)
	}
	if err = s.AuditMonitor(ctx, "monitor.observed", map[string]any{"repository": "conveyor"}); err != nil {
		t.Fatal(err)
	}
	status, err = s.MonitorStatus(ctx, true, now)
	if err != nil || status.CurrentError != "" || !status.BackoffUntil.IsZero() || !status.LastSuccessfulAt.Equal(now) || len(status.Activity) != 1 {
		t.Fatal("monitor recovery missing")
	}
	foreign := store.WithWorkspace(ctx, "foreign")
	status, err = s.MonitorStatus(foreign, true, now)
	if err != nil || len(status.Observations) != 0 || len(status.Activity) != 0 {
		t.Fatal("cross-workspace monitor data leaked")
	}
	if _, _, err = s.Observe(foreign, o); err == nil {
		t.Fatal("cross-workspace observation accepted")
	}
	sentinel := errors.New("callback failure")
	for range 2 {
		if err = s.WithMonitorSignalClassLock(ctx, "conveyor", monitor.DirectPush, func(context.Context) error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatal("callback failure lost or lock not released")
		}
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.WithMonitorSignalClassLock(ctx, "conveyor", monitor.DirectPush, func(context.Context) error { close(entered); <-release; return nil })
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first lock did not enter")
	}
	timeout, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err = s.WithMonitorSignalClassLock(timeout, "conveyor", monitor.DirectPush, func(context.Context) error { t.Error("same signal class entered concurrently"); return nil })
	close(release)
	if err == nil {
		t.Fatal("contended lock did not cancel")
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	// Task-dependent conformance stays deferred without seeding substitute tasks.
	if _, _, err = s.RecordDrift(ctx, monitor.Drift{ID: "missing-task", WorkspaceID: "identity-fixture", Repository: "conveyor", Kind: monitor.DirectPush, TaskID: "missing", DetectedAt: now}); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("missing drift parent accepted")
	}
}

// TestMonitorStatusPageBoundedReadsIntegration proves on a real SingleStore
// that a status page with a nonzero offset reads one COUNT(*) and one
// LIMIT/OFFSET page per history, one repository status read, and for the open
// drift one whole count with the oldest time and then one LIMIT/OFFSET page.
// Every observation and activity row outside the page carries a
// sentinel, and the recorder sees every value the driver returns, so an
// unbounded read fails even when the response is short. Activity rows share
// one time, so the page order is the numeric id tie-break
// (component-monitor-drift; DEC-197).
func TestMonitorStatusPageBoundedReadsIntegration(t *testing.T) {
	const sentinel = "SINGLESTORE-MONITOR-OFF-PAGE-SENTINEL"
	st := integrationStore(t)
	ws := "monitor-page-" + strings.ToLower(core.NewTaskID())
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	const limit, offset, observations, activity = 5, 3, 30, 12
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := range observations {
		occurrence := fmt.Sprintf("commit-%03d", i)
		// Newest first, the page holds indexes 26 down to 22.
		marker := "on-page"
		if i > observations-1-offset || i < observations-offset-limit {
			marker = sentinel
		}
		if _, _, err := st.Observe(ctx, monitor.Observation{WorkspaceID: ws, Repository: "conveyor", Kind: monitor.DirectPush, OccurrenceID: occurrence, SourceURL: "https://example.test/" + occurrence, CommitSHA: occurrence, ObservedAt: base.Add(time.Duration(i) * time.Second), Context: map[string]string{"marker": marker}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range activity {
		if err := st.AuditMonitor(ctx, "monitor.observed", map[string]any{"index": i}); err != nil {
			t.Fatal(err)
		}
	}
	tiedAt := base.Add(time.Hour)
	if _, err := st.db.ExecContext(ctx, "UPDATE monitor_activity SET at=? WHERE workspace_id=?", tiedAt, ws); err != nil {
		t.Fatal(err)
	}
	full, err := st.MonitorStatus(ctx, true, base)
	if err != nil || len(full.Activity) != activity {
		t.Fatalf("full activity=%d err=%v", len(full.Activity), err)
	}
	ids := make([]int64, 0, activity)
	for _, row := range full.Activity {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	wantActivity := ids[offset : offset+limit]
	for _, id := range ids {
		if !slices.Contains(wantActivity, id) {
			if _, err = st.db.ExecContext(ctx, "UPDATE monitor_activity SET payload_json=? WHERE workspace_id=? AND id=?", `{"marker":"`+sentinel+`"}`, ws, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	task := core.Task{ID: "monitor-page-" + strings.ToLower(core.NewTaskID()), Workspace: ws, Repo: "conveyor", Title: "Monitor page", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: base}
	task.Branch = "conveyor/task-" + task.ID
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, _, err = st.RecordDrift(ctx, monitor.Drift{ID: fmt.Sprintf("page-drift-%d", i), WorkspaceID: ws, Repository: "conveyor", Kind: monitor.DirectPush, SourceURL: "https://example.test/drift", TaskID: task.ID, DetectedAt: base.Add(-time.Duration(i+1) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}

	recorder := &selectedBytesRecorder{needles: [][]byte{[]byte(sentinel)}}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	recorder.start()
	page, err := recorded.MonitorStatusPage(ctx, true, base, monitor.StatusPageQuery{Limit: limit, Offset: offset})
	queries, hits := recorder.stop()
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("the page read returned off-page rows: %v", hits)
	}
	reads := map[string]int{}
	var driftReads []string
	for _, query := range queries {
		if strings.Contains(query, "repository_drift") {
			driftReads = append(driftReads, query)
		}
		for _, table := range []string{"monitor_status", "monitor_activity", "monitor_observations", "repository_drift"} {
			if !strings.Contains(query, "FROM "+table) {
				continue
			}
			reads[table]++
			if (table == "monitor_activity" || table == "monitor_observations") && !strings.Contains(query, "COUNT(*) FROM "+table) && !strings.Contains(query, "DESC LIMIT ? OFFSET ?") {
				t.Fatalf("unbounded %s read: %s", table, query)
			}
		}
	}
	if reads["monitor_observations"] != 2 || reads["monitor_activity"] != 2 || reads["monitor_status"] != 1 {
		t.Fatalf("status page reads=%v", reads)
	}
	if want := []string{monitorDriftCountSQL, monitorDriftPageSQL}; !slices.Equal(driftReads, want) {
		t.Fatalf("drift reads=%q, want %q", driftReads, want)
	}
	// Offset 3 is past both open records: no row, the whole count, and the age
	// of the older one.
	if page.DriftCount != 2 || page.Drift == nil || len(page.Drift) != 0 || page.OldestDriftAge != 2*time.Hour {
		t.Fatalf("drift past the end count=%d rows=%+v oldest=%s", page.DriftCount, page.Drift, page.OldestDriftAge)
	}
	// The same reader sees the second record on a page that holds it.
	held, err := recorded.MonitorStatusPage(ctx, true, base, monitor.StatusPageQuery{Limit: limit, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if held.DriftCount != 2 || len(held.Drift) != 1 || held.Drift[0].ID != "page-drift-0" || held.OldestDriftAge != 2*time.Hour {
		t.Fatalf("drift at offset 1 count=%d rows=%+v oldest=%s", held.DriftCount, held.Drift, held.OldestDriftAge)
	}
	if *page.ObservationsTotal != observations || *page.ActivityTotal != activity || len(page.Observations) != limit || len(page.Activity) != limit {
		t.Fatalf("page totals=%d/%d rows=%d/%d", *page.ObservationsTotal, *page.ActivityTotal, len(page.Observations), len(page.Activity))
	}
	for i, record := range page.Observations {
		if want := fmt.Sprintf("commit-%03d", observations-1-offset-i); record.OccurrenceID != want || record.Context["marker"] != "on-page" {
			t.Fatalf("observation %d is %s %v, want %s", i, record.OccurrenceID, record.Context, want)
		}
	}
	for i, row := range page.Activity {
		if row.ID != wantActivity[i] || !row.At.Equal(tiedAt) {
			t.Fatalf("activity %d id=%d at=%s, want id %d", i, row.ID, row.At, wantActivity[i])
		}
	}
}
