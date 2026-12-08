package postgres

import (
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// TestActivityRevisionMigrationCutoverIntegration upgrades a pre-190
// database that holds workspaces, events, and users
// (component-persistence v118 invariants 32, 36, and 37).
//
//   - A start that cannot take its writer fence within the session's
//     lock_timeout fails, and nothing of migration 190 commits: the ledger
//     stays at 189 and no counter table or trigger exists.
//   - A real start waits for a transaction that is still adding an event,
//     and a writer that arrives during the upgrade waits behind it. Both
//     events are counted once: the late one by the backfill, the later one by
//     the installed trigger.
//   - The backfill equals a direct count and maximum per workspace, a
//     workspace with no events gets a zero row, the shared users row is
//     seeded, the staging table is empty, and the events rows that existed
//     before the upgrade keep their bytes.
//   - Two starts at once apply the migration once, a rerun of the file
//     keeps the counters exact, and a workspace created after the upgrade
//     is counted by the triggers.
func TestActivityRevisionMigrationCutoverIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	schema := "revisions_upgrade_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	openPool := func(params map[string]string) *pgxpool.Pool {
		t.Helper()
		config, err := pgxpool.ParseConfig(databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		config.ConnConfig.RuntimeParams["search_path"] = schema
		for key, value := range params {
			config.ConnConfig.RuntimeParams[key] = value
		}
		pool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	pool := openPool(nil)
	// The runner's own version bound stops the fixture before 190.
	if err = migrateControlPlaneToVersion(ctx, pool, 189); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	busy, quiet := "upgrade-busy-"+core.NewTaskID(), "upgrade-quiet-"+core.NewTaskID()
	for _, ws := range []string{busy, quiet} {
		if _, err = st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, ws), isolationConfig(ws)); err != nil {
			t.Fatal(err)
		}
	}
	// A workspace row with no events at all.
	empty := "upgrade-empty-" + core.NewTaskID()
	if _, err = pool.Exec(ctx, `INSERT INTO workspaces SELECT (jsonb_populate_record(NULL::workspaces, to_jsonb(w) || jsonb_build_object('id', $2::text, 'name', $2::text))).* FROM workspaces w WHERE w.id=$1`, busy, empty); err != nil {
		t.Fatal(err)
	}
	insertEvent := `INSERT INTO events (workspace_id, kind, actor_id, actor_role, payload_json) VALUES ($1,'config.updated','system','system','{"fixture":true}')`
	for range 40 {
		if _, err = pool.Exec(ctx, insertEvent, busy); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = pool.Exec(ctx, insertEvent, quiet); err != nil {
		t.Fatal(err)
	}
	if _, err = st.queries.InsertIdentityUser(ctx, db.InsertIdentityUserParams{ID: "usr_upgrade_" + core.NewTaskID(), Email: "upgrade-" + core.NewTaskID() + "@example.test", DisplayName: "Upgrade"}); err != nil {
		t.Fatal(err)
	}
	ledger := func(upTo int64) (int64, string) {
		t.Helper()
		var count int64
		var digest string
		if err := pool.QueryRow(ctx, `SELECT count(*), md5(coalesce(string_agg(e::text, '|' ORDER BY e.id), '')) FROM events e WHERE e.id <= $1`, upTo).Scan(&count, &digest); err != nil {
			t.Fatal(err)
		}
		return count, digest
	}
	var maxBefore int64
	if err = pool.QueryRow(ctx, `SELECT max(id) FROM events`).Scan(&maxBefore); err != nil {
		t.Fatal(err)
	}
	countBefore, digestBefore := ledger(maxBefore)
	state := func() (version int, table bool, triggers int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM conveyor_schema_migrations),
			to_regclass('workspace_activity_revisions') IS NOT NULL,
			(SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'conveyor_activity_%' AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace=current_schema()::regnamespace))`).Scan(&version, &table, &triggers); err != nil {
			t.Fatal(err)
		}
		return version, table, triggers
	}

	// A start that cannot take its fence stops, and nothing commits.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx) //nolint:errcheck -- a no-op after the explicit rollback
	if _, err = holder.Exec(ctx, `UPDATE users SET display_name=display_name`); err != nil {
		t.Fatal(err)
	}
	if err = Migrate(ctx, openPool(map[string]string{"lock_timeout": "300ms"})); err == nil || !strings.Contains(err.Error(), "190") {
		t.Fatalf("a start that cannot lock users = %v, want migration 190 to fail", err)
	}
	if err = holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if version, table, triggers := state(); version != 189 || table || triggers != 0 {
		t.Fatalf("after the failed start: version %d, counter table %t, triggers %d; want 189 and nothing", version, table, triggers)
	}

	// A transaction still adding an event when the upgrade starts. The
	// upgrade installs three triggers per covered table, the events capture,
	// and the commit flush.
	late, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback(ctx) //nolint:errcheck
	if _, err = late.Exec(ctx, insertEvent, busy); err != nil {
		t.Fatal(err)
	}
	upgraded := make(chan error, 1)
	go func() { upgraded <- Migrate(ctx, openPool(nil)) }()
	waitForLockWait := func(minimum int) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			var waiting int
			if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation WHERE NOT l.granted AND c.relnamespace=$1::regnamespace`, schema).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting >= minimum {
				return
			}
			select {
			case err := <-upgraded:
				t.Fatalf("the upgrade finished while a transaction was adding an event: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d lock waits, want %d", waiting, minimum)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitForLockWait(1)
	// An older binary's write that arrives during the upgrade waits behind
	// the fence and then goes through the installed trigger.
	writer := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, insertEvent, busy)
		writer <- err
	}()
	waitForLockWait(2)
	select {
	case err := <-writer:
		t.Fatalf("a write passed the fence before the upgrade committed: %v", err)
	default:
	}
	if err = late.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-upgraded; err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if err = <-writer; err != nil {
		t.Fatalf("the waiting write: %v", err)
	}
	// The unbounded upgrade applies 190 and every later embedded migration,
	// so the ledger holds 190 and reaches the latest embedded version.
	embeddedFiles, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal("list the embedded migrations failed")
	}
	latest, err := latestMigrationVersion(embeddedFiles)
	if err != nil {
		t.Fatal("read the latest embedded migration version failed")
	}
	var has190 bool
	if err = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM conveyor_schema_migrations WHERE version=190)`).Scan(&has190); err != nil {
		t.Fatal("read the migration 190 ledger row failed")
	}
	if version, table, triggers := state(); !has190 || version != latest || !table || triggers != 3*len(store.ActivityValidationTables)+2 {
		t.Fatalf("after the upgrade: 190 recorded %t, version %d of %d, counter table %t, triggers %d", has190, version, latest, table, triggers)
	}

	if count, digest := ledger(maxBefore); count != countBefore || digest != digestBefore {
		t.Fatalf("the upgrade changed the events that existed before it: %d rows %s, then %d rows %s", countBefore, digestBefore, count, digest)
	}
	st = newStore(pool)
	requireOracle := func(step string) {
		t.Helper()
		for _, ws := range []string{busy, quiet, empty} {
			var count, maxID, staged int64
			if err := pool.QueryRow(ctx, `SELECT count(*), coalesce(max(id), 0), (SELECT count(*) FROM workspace_activity_revision_pending) FROM events WHERE workspace_id=$1`, ws).Scan(&count, &maxID, &staged); err != nil {
				t.Fatal(err)
			}
			got, err := st.ReadActivityValidation(store.WithWorkspace(ctx, ws), time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if got.EventCount != count || got.EventMaxID != maxID || staged != 0 {
				t.Fatalf("%s: %s counters %d/%d, oracle %d/%d, staged %d", step, ws, got.EventCount, got.EventMaxID, count, maxID, staged)
			}
		}
	}
	requireOracle("after the upgrade")
	var rows, seededEmpty, seededUsers int
	if err = pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE workspace_id=$1 AND revision=0 AND event_count=0 AND event_max_id=0), count(*) FILTER (WHERE workspace_id='__global_users__' AND revision=0)
		FROM workspace_activity_revisions`, empty).Scan(&rows, &seededEmpty, &seededUsers); err != nil {
		t.Fatal(err)
	}
	if seededEmpty != 1 || seededUsers != 1 {
		t.Fatalf("baseline rows %d: empty workspace %d, users %d; want one each", rows, seededEmpty, seededUsers)
	}

	// Two starts at once apply nothing twice.
	replays := make(chan error, 2)
	for range 2 {
		go func() { replays <- Migrate(ctx, openPool(nil)) }()
	}
	for range 2 {
		if err := <-replays; err != nil {
			t.Fatalf("concurrent start: %v", err)
		}
	}
	var applied int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM conveyor_schema_migrations WHERE version=190`).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("version 190 recorded %d times, err %v", applied, err)
	}
	requireOracle("after concurrent starts")

	// The file runs again on a database that already has it, as the
	// upgrade tests that replay later migrations do: the event counts are
	// set to the exact aggregate again and no revision moves.
	revisionsOf := func() string {
		t.Helper()
		var out string
		if err := pool.QueryRow(ctx, `SELECT string_agg(workspace_id || '=' || revision, ',' ORDER BY workspace_id) FROM workspace_activity_revisions`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	revisionsBefore := revisionsOf()
	if _, err = pool.Exec(ctx, `DELETE FROM conveyor_schema_migrations WHERE version=190`); err != nil {
		t.Fatal(err)
	}
	if err = Migrate(ctx, pool); err != nil {
		t.Fatalf("rerun of migration 190: %v", err)
	}
	requireOracle("after a rerun")
	if after := revisionsOf(); after != revisionsBefore {
		t.Fatalf("a rerun moved revisions: %s then %s", revisionsBefore, after)
	}

	// A workspace created after the upgrade is counted by the triggers.
	fresh := "upgrade-fresh-" + core.NewTaskID()
	if _, err = st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, fresh), isolationConfig(fresh)); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, insertEvent, fresh); err != nil {
		t.Fatal(err)
	}
	var count, maxID int64
	if err = pool.QueryRow(ctx, `SELECT count(*), max(id) FROM events WHERE workspace_id=$1`, fresh).Scan(&count, &maxID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ReadActivityValidation(store.WithWorkspace(ctx, fresh), time.Now()); err != nil || got.EventCount != count || got.EventMaxID != maxID || count < 1 {
		t.Fatalf("new workspace counters %+v, oracle %d/%d, err %v", got, count, maxID, err)
	}
	requireOracle("after a new workspace")
}
