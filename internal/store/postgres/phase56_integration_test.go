package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestPhase56MonitorPersistenceAndWorkspaceIsolationIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "phase56-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), workspace)
	cfg := &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}
	if _, err = st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{
		ID: core.NewTaskID(), Workspace: workspace, Repo: "repo", Source: "monitor:direct_push",
		IntakeKey: "monitor:direct_push:repo:abc", State: core.TaskQueued,
		NextStage: core.StageTriage, CreatedAt: now,
	}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	observation := monitor.Observation{
		WorkspaceID: workspace, Repository: "repo", Kind: monitor.DirectPush,
		OccurrenceID: "abc", SourceURL: "https://example.test/commit/abc",
		CommitSHA: "abc", ObservedAt: now,
	}
	if _, fresh, observeErr := st.Observe(ctx, observation); observeErr != nil || !fresh {
		t.Fatalf("fresh=%t err=%v", fresh, observeErr)
	}
	if _, fresh, observeErr := st.Observe(ctx, observation); observeErr != nil || fresh {
		t.Fatalf("duplicate fresh=%t err=%v", fresh, observeErr)
	}
	if _, err = st.LinkTask(ctx, observation.Identity(), task.ID, "created"); err != nil {
		t.Fatal(err)
	}
	if err = st.AuditMonitor(ctx, "monitor.task_created", map[string]any{"task_id": task.ID}); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{
		ID: observation.Identity(), WorkspaceID: workspace, Repository: "repo",
		Kind: monitor.DirectPush, SourceURL: observation.SourceURL, CommitSHA: "abc",
		TaskID: task.ID, DetectedAt: now,
	}
	if _, fresh, err := st.RecordDrift(ctx, drift); err != nil || !fresh {
		t.Fatalf("drift fresh=%t err=%v", fresh, err)
	}
	restarted, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	status, err := restarted.MonitorStatus(ctx, true, now.Add(time.Hour))
	if err != nil || status.DriftCount != 1 || len(status.Observations) != 1 ||
		status.Observations[0].DeduplicatedCount != 1 || status.Observations[0].TaskID != task.ID ||
		len(status.Activity) != 1 || status.Activity[0].Kind != "monitor.task_created" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	other := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), workspace+"-other")
	if otherStatus, otherErr := restarted.MonitorStatus(other, true, now); otherErr == nil && (otherStatus.DriftCount != 0 || len(otherStatus.Observations) != 0) {
		t.Fatalf("cross-workspace status=%+v", otherStatus)
	}
	if _, err = restarted.ResolveDrift(ctx, drift.ID, "conflict_resolved", ""); err != nil {
		t.Fatal(err)
	}
	status, err = restarted.MonitorStatus(ctx, true, now.Add(2*time.Hour))
	if err != nil || status.DriftCount != 0 {
		t.Fatalf("resolved status=%+v err=%v", status, err)
	}
}

func TestDriftRequirementAmendmentIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "drift-amendment-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
	cfg := &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}
	if _, err = st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Runtime intent"}, core.RequirementVersion{
		Content: "# Runtime behavior remains aligned.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Outside changes require reconciliation."}},
		Origin: core.RequirementOriginChat, OriginSessionID: "session-runtime",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, 1); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: workspace, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + taskID, Title: "Drift task", State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	drift := monitor.Drift{ID: "drift-" + core.NewTaskID(), WorkspaceID: workspace, Repository: "repo", Kind: monitor.DirectPush,
		SourceURL: "https://example.test/commit/amend", CommitSHA: "amend", RequirementID: requirement.ID, TaskID: task.ID, DetectedAt: time.Now().UTC()}
	if _, fresh, recordErr := st.RecordDrift(ctx, drift); recordErr != nil || !fresh {
		t.Fatalf("fresh=%t err=%v", fresh, recordErr)
	}
	if _, err = st.ResolveDrift(ctx, drift.ID, "requirements_amended", ""); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ResolveDrift(ctx, drift.ID, "requirements_amended", ""); err != nil {
		t.Fatal(err)
	}
	versions, err := st.ListRequirementVersions(ctx, requirement.ID)
	if err != nil || len(versions) != 2 || versions[1].OriginDriftID != drift.ID || versions[1].Confirmed {
		t.Fatalf("versions=%+v err=%v", versions, err)
	}
	reconciledEvents := func(reader *Store) int {
		events, eventsErr := reader.ListEvents(ctx, task.ID)
		if eventsErr != nil {
			t.Fatal(eventsErr)
		}
		reconciled := 0
		for _, event := range events {
			if event.Kind == "monitor.drift_reconciled" {
				reconciled++
			}
		}
		return reconciled
	}
	// The proposal leaves the drift open until its linked version is
	// confirmed (DEC-46; req-delivery-and-forge AC-4.2, AC-4.3).
	if count := reconciledEvents(st); count != 0 {
		t.Fatalf("open amendment reconciliation events=%d", count)
	}
	// A restarted store reads the durable link and confirmation closes the
	// drift in the same transaction.
	restarted, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	status, err := restarted.MonitorStatus(ctx, true, time.Now().UTC())
	if err != nil || status.DriftCount != 1 || status.Drift[0].ID != drift.ID || status.Drift[0].RequirementID != requirement.ID {
		t.Fatalf("restarted status=%+v err=%v", status.Drift, err)
	}
	if _, _, err = restarted.ConfirmRequirementVersion(ctx, requirement.ID, versions[1].Version); err != nil {
		t.Fatal(err)
	}
	if _, _, err = restarted.ConfirmRequirementVersion(ctx, requirement.ID, versions[1].Version); err != nil {
		t.Fatal(err)
	}
	status, err = restarted.MonitorStatus(ctx, true, time.Now().UTC())
	if err != nil || status.DriftCount != 0 {
		t.Fatalf("confirmed status=%+v err=%v", status.Drift, err)
	}
	if count := reconciledEvents(restarted); count != 1 {
		t.Fatalf("confirmed amendment reconciliation events=%d", count)
	}
	resolved, err := restarted.ResolveDrift(ctx, drift.ID, "requirements_amended", "")
	if err != nil || resolved.Outcome != "requirements_amended" || resolved.ResolvedAt.IsZero() {
		t.Fatalf("resolved replay=%+v err=%v", resolved, err)
	}
}

// A pending drift amendment on an archived requirement cannot be made through
// store calls, so this test writes one directly. The retry must refuse it
// before it reads any version, and must reuse it once the requirement is
// restored.
func TestPostgresArchivedDriftPendingRetryIntegration(t *testing.T) {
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
	workspace := "archived-drift-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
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
		if readErr := pool.QueryRow(ctx, "SELECT workspace_id,requirement_id,version,content,statements_json,origin,origin_session_id,origin_drift_id,confirmed,retired,created_at FROM requirement_versions WHERE workspace_id=$1 AND requirement_id=$2 AND version=2", workspace, requirement.ID).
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
	inserted, err := pool.Exec(ctx, "INSERT INTO requirement_versions (workspace_id,requirement_id,version,content,statements_json,origin,origin_session_id,origin_drift_id,confirmed,retired,created_at) VALUES ($1,$2,2,$3,$4,'drift_amendment','',$5,false,false,$6)",
		workspace, requirement.ID, seeded.content, seeded.statements, drift.ID, seededAt)
	if err != nil {
		t.Fatal(err)
	}
	if inserted.RowsAffected() != 1 {
		t.Fatalf("seeded %d pending versions, want 1", inserted.RowsAffected())
	}
	if pending := readPending(); pending != seeded {
		t.Fatalf("seeded pending version=%+v, want %+v", pending, seeded)
	}
	resolve := func() (monitor.Drift, []string, error) {
		recorder.reset()
		resolved, resolveErr := st.ResolveDrift(ctx, drift.ID, "requirements_amended", "")
		return resolved, recorder.snapshot(), resolveErr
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
	if steps, want := trace(queries), []string{"drift", "locked requirement with archive flag", "locked drift", "version", "pending version"}; !slices.Equal(steps, want) {
		t.Fatalf("restored retry reads=%q, want %q", steps, want)
	}
	assertUnchanged(restored, observe())
	if pending := readPending(); pending != seeded {
		t.Fatalf("pending version after retry=%+v, want %+v", pending, seeded)
	}
}
