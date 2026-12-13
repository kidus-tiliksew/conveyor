package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestForumMigrationIntegration upgrades a pre-194 database to migration 194
// (req-forum AC-2.1; component-forum invariant 2; component-persistence v118
// invariant 32).
//
//   - A start that cannot take its workspaces lock within lock_timeout
//     fails, nothing of 194 commits, and the ledger stays at 193, so the
//     fault blocks only that start and leaves no half-seeded workspace.
//   - Two starts at once apply 194 once and seed every workspace that
//     existed, including one an old binary inserted while the first start
//     waited, with the four defaults exactly once.
//   - A replay of the file keeps a renamed, reconfigured, or archived
//     default and restores only a missing slug.
//   - A workspace created after the upgrade seeds through the trigger on
//     both creation paths, a refused or rolled-back creation leaves no
//     sub-forum, and the events scope check admits the nine Forum kinds
//     without a task and still refuses an unknown task-less kind.
func TestForumMigrationIntegration(t *testing.T) {
	databaseURL := integrationDatabaseURL(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	schema := "forum_upgrade_" + strings.ReplaceAll(core.NewTaskID(), "-", "_")
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	// Registered before any pool, so it runs after every pool closed.
	t.Cleanup(func() {
		cleanup, err := pgxpool.New(context.Background(), databaseURL)
		if err != nil {
			t.Error(err)
			return
		}
		defer cleanup.Close()
		if _, err := cleanup.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	openPool := func(params map[string]string) *pgxpool.Pool {
		t.Helper()
		poolConfig, err := pgxpool.ParseConfig(databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		poolConfig.ConnConfig.RuntimeParams["search_path"] = schema
		for key, value := range params {
			poolConfig.ConnConfig.RuntimeParams[key] = value
		}
		pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	pool := openPool(nil)
	if err = migrateControlPlaneToVersion(ctx, pool, 193); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	first, second := "forum-upgrade-a-"+core.NewTaskID(), "forum-upgrade-b-"+core.NewTaskID()
	for _, ws := range []string{first, second} {
		if _, err = st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, ws), isolationConfig(ws)); err != nil {
			t.Fatal(err)
		}
	}
	state := func() (int, bool) {
		t.Helper()
		var version int
		var table bool
		if err := pool.QueryRow(ctx, `SELECT (SELECT max(version) FROM conveyor_schema_migrations), to_regclass('forum_subforums') IS NOT NULL`).Scan(&version, &table); err != nil {
			t.Fatal(err)
		}
		return version, table
	}

	// An old binary's open workspace insert holds the table; a start that
	// cannot lock it in time fails whole.
	late := "forum-upgrade-late-" + core.NewTaskID()
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background()) //nolint:errcheck // a no-op after commit
	if _, err = holder.Exec(ctx, `INSERT INTO workspaces SELECT (jsonb_populate_record(NULL::workspaces, to_jsonb(w) || jsonb_build_object('id', $2::text, 'name', $2::text))).* FROM workspaces w WHERE w.id=$1`, first, late); err != nil {
		t.Fatal(err)
	}
	impatient := openPool(map[string]string{"lock_timeout": "200ms"})
	if err := migrateControlPlane(ctx, impatient); err == nil {
		t.Fatal("a start that could not lock workspaces applied 194")
	}
	if version, table := state(); version != 193 || table {
		t.Fatalf("after the failed start: ledger %d, forum table %v", version, table)
	}
	if err = holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Two starts at once apply 194 once.
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- migrateControlPlane(ctx, pool) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var applied int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM conveyor_schema_migrations WHERE version=194`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("194 applied %d times", applied)
	}
	requireSeeds := func(t *testing.T, ws string) map[string]store.ForumSubforum {
		t.Helper()
		page, err := st.ListForumSubforums(store.WithWorkspace(ctx, ws), store.ForumSubforumQuery{IncludeArchived: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Subforums) == 0 {
			t.Fatalf("%s holds no sub-forum", ws)
		}
		bySlug := map[string]store.ForumSubforum{}
		for _, subforum := range page.Subforums {
			if _, repeated := bySlug[subforum.Slug]; repeated {
				t.Fatalf("%s holds slug %s twice", ws, subforum.Slug)
			}
			bySlug[subforum.Slug] = subforum
		}
		for _, seed := range store.ForumDefaultSubforums(ws, store.ForumTime(page.Subforums[0].CreatedAt)) {
			got, ok := bySlug[seed.Slug]
			if !ok || got.ID != seed.ID {
				t.Fatalf("%s lacks default %s: %+v", ws, seed.Slug, page.Subforums)
			}
		}
		return bySlug
	}
	for _, ws := range []string{first, second, late} {
		seeds := requireSeeds(t, ws)
		if len(seeds) != 4 || seeds["observations"].MaxAgentRounds != 1 || seeds["product"].MaxAgentRounds != 3 || seeds["general"].HumansOnly || seeds["architecture"].Name != "Architecture" {
			t.Fatalf("%s seeds = %+v", ws, seeds)
		}
	}

	// A replay keeps customizations and restores only a missing slug.
	person := store.WithWorkspace(ctx, first)
	renamed, rounds := "Ideas", 7
	if _, err = st.UpdateForumSubforum(person, store.ForumDefaultSubforumIDs["product"], store.ForumSubforumPatch{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpdateForumSubforum(person, store.ForumDefaultSubforumIDs["observations"], store.ForumSubforumPatch{MaxAgentRounds: &rounds}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ArchiveForumSubforum(person, store.ForumDefaultSubforumIDs["general"]); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `DELETE FROM forum_subforums WHERE workspace_id=$1 AND slug='architecture'`, second); err != nil {
		t.Fatal(err)
	}
	raw, err := migrationFiles.ReadFile("migrations/194_workspace_forum.sql")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Rollback(context.Background()) //nolint:errcheck // a no-op after commit
	if _, err = replay.Exec(ctx, string(raw)); err != nil {
		t.Fatal(err)
	}
	if err = replay.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	kept := requireSeeds(t, first)
	if kept["product"].Name != renamed || kept["observations"].MaxAgentRounds != rounds || !kept["general"].Archived() {
		t.Fatalf("a replay reset a customized default: %+v", kept)
	}
	if restored := requireSeeds(t, second); restored["architecture"].MaxAgentRounds != 3 {
		t.Fatalf("a replay did not restore the missing slug: %+v", restored)
	}

	// New workspaces seed on both creation paths; refused and rolled-back
	// creations leave nothing.
	created := "forum-created-" + core.NewTaskID()
	if _, err = st.CreateWorkspace(store.WithWorkspace(ctx, created), created, created, &config.Config{Workspace: created}); err != nil {
		t.Fatal(err)
	}
	requireSeeds(t, created)
	if _, err = st.CreateWorkspace(store.WithWorkspace(ctx, created), created, created+"-again", &config.Config{Workspace: created}); !errors.Is(err, store.ErrWorkspaceConflict) {
		t.Fatalf("a duplicate create err=%v", err)
	}
	if seeds := requireSeeds(t, created); len(seeds) != 4 {
		t.Fatalf("a refused create changed the seeds: %+v", seeds)
	}
	bootstrapped := "forum-bootstrap-" + core.NewTaskID()
	if _, err = st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, bootstrapped), isolationConfig(bootstrapped)); err != nil {
		t.Fatal(err)
	}
	requireSeeds(t, bootstrapped)
	rolledBack := "forum-rolled-back-" + core.NewTaskID()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // a no-op after commit
	if _, err = tx.Exec(ctx, `INSERT INTO workspaces SELECT (jsonb_populate_record(NULL::workspaces, to_jsonb(w) || jsonb_build_object('id', $2::text, 'name', $2::text))).* FROM workspaces w WHERE w.id=$1`, first, rolledBack); err != nil {
		t.Fatal(err)
	}
	var inTx int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM forum_subforums WHERE workspace_id=$1`, rolledBack).Scan(&inTx); err != nil {
		t.Fatal(err)
	}
	if inTx != 4 {
		t.Fatalf("the insert trigger seeded %d sub-forums", inTx)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM forum_subforums WHERE workspace_id=$1`, rolledBack).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("a rolled-back creation left %d sub-forums", left)
	}

	// The scope check admits the Forum kinds without a task.
	for _, kind := range store.ForumAuditEventKinds {
		if _, err = pool.Exec(ctx, `INSERT INTO events (workspace_id, kind, actor_id, actor_role, payload_json) VALUES ($1, $2, 'system', 'system', '{}')`, first, kind); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	_, err = pool.Exec(ctx, `INSERT INTO events (workspace_id, kind, actor_id, actor_role, payload_json) VALUES ($1, 'forum.unknown', 'system', 'system', '{}')`, first)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("an unknown task-less kind err=%v", err)
	}
}
