package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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

// A pending drift amendment on an archived requirement cannot be made through
// store calls, so this test writes one directly. The retry must refuse it
// before it reads any version, and must reuse it once the requirement is
// restored.
func TestSingleStoreArchivedDriftPendingRetryIntegration(t *testing.T) {
	st := integrationStore(t)
	workspace := "archived-drift-" + strings.ToLower(core.NewTaskID())
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Archived runtime intent"}, core.RequirementVersion{
		Content: "# Runtime behavior remains aligned.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Outside changes require reconciliation."}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-runtime",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveRequirement(ctx, requirement.ID, "operator", nil); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: workspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + taskID, Title: "Drift task", State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{ID: "drift-" + core.NewTaskID(), WorkspaceID: workspace, Repository: "repo", Kind: monitor.DirectPush,
		SourceURL: "https://example.test/commit/archived", CommitSHA: "archived", RequirementID: requirement.ID, TaskID: task.ID,
		DetectedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if _, fresh, recordErr := st.RecordDrift(ctx, drift); recordErr != nil || !fresh {
		t.Fatalf("fresh=%t err=%v", fresh, recordErr)
	}
	type archivedDriftAmendmentState struct {
		drift, requirement            string
		versions                      []string
		link, outcome                 string
		open                          bool
		requirementKinds, taskKinds   map[string]int
		requirementEvents, taskEvents int
	}
	encode := func(value any) string {
		t.Helper()
		encoded, encodeErr := json.Marshal(value)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		return string(encoded)
	}
	encodeDrift := func(d monitor.Drift) string {
		t.Helper()
		d.DetectedAt, d.ResolvedAt = d.DetectedAt.UTC(), d.ResolvedAt.UTC()
		return encode(d)
	}
	// Records are kept as JSON text with UTC times, so they compare by instant.
	observe := func() archivedDriftAmendmentState {
		t.Helper()
		// RecordDrift on an existing identity reports the stored record.
		stored, fresh, readErr := st.RecordDrift(ctx, drift)
		if readErr != nil || fresh {
			t.Fatalf("read drift fresh=%t err=%v", fresh, readErr)
		}
		state := archivedDriftAmendmentState{drift: encodeDrift(stored), link: stored.RequirementID, outcome: stored.Outcome,
			requirementKinds: map[string]int{}, taskKinds: map[string]int{}}
		unresolved, readErr := st.ListUnresolvedDrift(ctx)
		if readErr != nil {
			t.Fatal(readErr)
		}
		state.open = slices.ContainsFunc(unresolved, func(d monitor.Drift) bool { return d.ID == drift.ID })
		document, readErr := st.GetRequirement(ctx, requirement.ID)
		if readErr != nil {
			t.Fatal(readErr)
		}
		document.ArchivedAt, document.CreatedAt, document.UpdatedAt = document.ArchivedAt.UTC(), document.CreatedAt.UTC(), document.UpdatedAt.UTC()
		state.requirement = encode(document)
		versions, readErr := st.ListRequirementVersions(ctx, requirement.ID)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, version := range versions {
			version.ConfirmedAt, version.RetiredAt, version.CreatedAt = version.ConfirmedAt.UTC(), version.RetiredAt.UTC(), version.CreatedAt.UTC()
			state.versions = append(state.versions, encode(version))
		}
		requirementEvents, readErr := st.ListRequirementEvents(ctx, requirement.ID)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, event := range requirementEvents {
			state.requirementKinds[event.Kind]++
		}
		taskEvents, readErr := st.ListEvents(ctx, task.ID)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, event := range taskEvents {
			state.taskKinds[event.Kind]++
		}
		state.requirementEvents, state.taskEvents = len(requirementEvents), len(taskEvents)
		return state
	}
	assertUnchanged := func(want, got archivedDriftAmendmentState) {
		t.Helper()
		if got.drift != want.drift || got.open != want.open {
			t.Fatalf("persisted drift changed: open=%t %s, want open=%t %s", got.open, got.drift, want.open, want.drift)
		}
		if got.requirement != want.requirement {
			t.Fatalf("requirement changed: %s, want %s", got.requirement, want.requirement)
		}
		if !slices.Equal(got.versions, want.versions) {
			t.Fatalf("requirement versions changed: %s, want %s", got.versions, want.versions)
		}
		if got.requirementEvents != want.requirementEvents || got.taskEvents != want.taskEvents {
			t.Fatalf("events changed: requirement %v task %v, want requirement %v task %v", got.requirementKinds, got.taskKinds, want.requirementKinds, want.taskKinds)
		}
	}
	type pendingVersion struct {
		workspace, requirement, content, origin, session, drift string
		version                                                 int
		confirmed, retired                                      bool
		statements                                              string
		createdAt                                               int64
	}
	// Database engines format JSON differently, so statements compare decoded
	// and encoded again.
	canonical := func(raw []byte) string {
		t.Helper()
		var statements []core.RequirementStatement
		if decodeErr := json.Unmarshal(raw, &statements); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		return encode(statements)
	}
	readPending := func() pendingVersion {
		t.Helper()
		var pending pendingVersion
		var statements []byte
		var createdAt time.Time
		if readErr := st.db.QueryRowContext(ctx, "SELECT workspace_id,requirement_id,version,content,statements_json,origin,origin_session_id,origin_drift_id,confirmed,retired,created_at FROM requirement_versions WHERE workspace_id=? AND requirement_id=? AND version=2", workspace, requirement.ID).
			Scan(&pending.workspace, &pending.requirement, &pending.version, &pending.content, &statements, &pending.origin, &pending.session, &pending.drift, &pending.confirmed, &pending.retired, &createdAt); readErr != nil {
			t.Fatal(readErr)
		}
		pending.statements, pending.createdAt = canonical(statements), createdAt.UnixMicro()
		return pending
	}

	current, err := st.GetRequirementVersion(ctx, requirement.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := store.DriftAmendmentVersion(drift, current)
	if err != nil {
		t.Fatal(err)
	}
	seeded := pendingVersion{workspace: workspace, requirement: requirement.ID, version: 2, content: proposal.Content,
		origin: "drift_amendment", drift: drift.ID, statements: encode(proposal.Statements)}
	seededAt := time.Now().UTC().Truncate(time.Microsecond)
	seeded.createdAt = seededAt.UnixMicro()
	inserted, err := st.db.ExecContext(ctx, "INSERT INTO requirement_versions (workspace_id,requirement_id,version,content,statements_json,origin,origin_session_id,origin_drift_id,confirmed,retired,created_at) VALUES (?,?,2,?,?,'drift_amendment','',?,false,false,?)",
		workspace, requirement.ID, seeded.content, seeded.statements, drift.ID, seededAt)
	if err != nil {
		t.Fatal(err)
	}
	if rows, rowsErr := inserted.RowsAffected(); rowsErr != nil || rows != 1 {
		t.Fatalf("seeded %d pending versions err=%v, want 1", rows, rowsErr)
	}
	if pending := readPending(); pending != seeded {
		t.Fatalf("seeded pending version=%+v, want %+v", pending, seeded)
	}

	recorder := &selectedBytesRecorder{}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	resolve := func() (monitor.Drift, []string, error) {
		recorder.start()
		resolved, resolveErr := recorded.ResolveDrift(ctx, drift.ID, "requirements_amended", "")
		queries, _ := recorder.stop()
		return resolved, queries, resolveErr
	}

	// The trace names the reads in the order the store issued them. Only the
	// order shows that the refusal waited for the locked drift read and came
	// before any version read: the result alone would be the same.
	trace := func(queries []string) []string {
		t.Helper()
		var steps []string
		for _, query := range queries {
			query = strings.Join(strings.Fields(query), " ")
			locked := strings.HasSuffix(query, "FOR UPDATE")
			switch {
			case !strings.HasPrefix(query, "SELECT "):
			case strings.Contains(query, " FROM repository_drift ") && locked:
				steps = append(steps, "locked drift")
			case strings.Contains(query, " FROM repository_drift "):
				steps = append(steps, "drift")
			case strings.Contains(query, " FROM requirement_versions ") && strings.Contains(query, "origin_drift_id=") &&
				strings.Contains(query, "origin=") && strings.Contains(query, "NOT confirmed AND NOT retired"):
				steps = append(steps, "pending version")
			case strings.Contains(query, " FROM requirement_versions "):
				steps = append(steps, "version")
			case strings.Contains(query, " FROM requirements ") && locked && strings.Contains(query, "archived_at IS NOT NULL AS archived"):
				steps = append(steps, "locked requirement with archive flag")
			case strings.Contains(query, " FROM requirements "):
				steps = append(steps, "requirement")
			}
		}
		return steps
	}

	before := observe()
	if !before.open || before.link != requirement.ID || before.outcome != "" || len(before.versions) != 2 ||
		before.requirementKinds["requirement.version_proposed"] != 1 || before.requirementKinds["requirement.archived"] != 1 ||
		before.taskKinds["task.created"] != 1 {
		t.Fatalf("seeded fixture=%+v", before)
	}
	got, queries, err := resolve()
	var refused *store.RequirementArchivedError
	if !errors.As(err, &refused) || refused.RequirementID != requirement.ID {
		t.Fatalf("archived retry drift=%+v err=%v, want requirement %s refused as archived", got, err, requirement.ID)
	}
	if !reflect.DeepEqual(got, monitor.Drift{}) {
		t.Fatalf("refused retry returned drift %+v", got)
	}
	if steps, want := trace(queries), []string{"drift", "locked requirement with archive flag", "locked drift"}; !slices.Equal(steps, want) {
		t.Fatalf("refused retry reads=%q, want %q", steps, want)
	}
	assertUnchanged(before, observe())

	// Restoring the same requirement makes the same pending version reachable,
	// so the refusal above came from the archive and not from the seed.
	if err = st.RestoreRequirement(ctx, requirement.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	if pending := readPending(); pending != seeded {
		t.Fatalf("pending version after restore=%+v, want %+v", pending, seeded)
	}
	restored := observe()
	if restored.requirement == before.requirement || restored.requirementEvents <= before.requirementEvents {
		t.Fatalf("restore was not observed: %+v", restored)
	}
	got, queries, err = resolve()
	if err != nil || encodeDrift(got) != restored.drift {
		t.Fatalf("restored retry drift=%+v err=%v, want %s", got, err, restored.drift)
	}
	if steps, want := trace(queries), []string{"drift", "locked requirement with archive flag", "locked drift", "pending version", "requirement"}; !slices.Equal(steps, want) {
		t.Fatalf("restored retry reads=%q, want %q", steps, want)
	}
	assertUnchanged(restored, observe())
	if pending := readPending(); pending != seeded {
		t.Fatalf("pending version after retry=%+v, want %+v", pending, seeded)
	}
}
