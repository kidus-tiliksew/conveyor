package singlestore

import (
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestForumMigrationReplayIntegration replays migration 0064 after a start
// stopped between its DDL, its Go seed step, and its ledger row
// (req-forum AC-2.1; component-forum invariant 2; component-persistence v118
// invariant 32).
//
//   - The 0064 ledger row is missing, as after a crash before the ledger
//     insert, and one 0064 table is missing, as after a stop partway
//     through the DDL. Two starts at once then apply 0064 once.
//   - The seed step inserts only missing slugs: a workspace an old binary
//     inserted with no sub-forum gets all four, a workspace that lost one
//     default gets it back, and a renamed, reconfigured, or archived
//     default is never reset.
//   - A workspace created after the upgrade seeds itself, and a refused
//     duplicate creation changes nothing.
func TestForumMigrationReplayIntegration(t *testing.T) {
	st := openOwnedStore(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	customized, partial, bare := "forum-custom-"+core.NewTaskID(), "forum-partial-"+core.NewTaskID(), "forum-bare-"+core.NewTaskID()
	for _, ws := range []string{customized, partial} {
		if _, err := st.CreateWorkspace(store.WithWorkspace(ctx, ws), ws, ws, &config.Config{Workspace: ws}); err != nil {
			t.Fatal(err)
		}
	}
	person := store.WithWorkspace(ctx, customized)
	renamed, rounds := "Ideas", 9
	if _, err := st.UpdateForumSubforum(person, store.ForumDefaultSubforumIDs["product"], store.ForumSubforumPatch{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateForumSubforum(person, store.ForumDefaultSubforumIDs["observations"], store.ForumSubforumPatch{MaxAgentRounds: &rounds}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveForumSubforum(person, store.ForumDefaultSubforumIDs["general"]); err != nil {
		t.Fatal(err)
	}
	// Fixture setup below writes rows and schema directly, as an old binary
	// and an interrupted start would leave them.
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM forum_subforums WHERE workspace_id=? AND slug='architecture'`, []any{partial}},
		{`INSERT INTO workspaces (id, name, config_yaml) VALUES (?, ?, '')`, []any{bare, bare}},
		{`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, []any{forumMigrationVersion}},
		{`DROP TABLE IF EXISTS forum_read_cursors`, nil},
	} {
		if _, err := st.db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- st.migrate(ctx) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var applied, cursors int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, forumMigrationVersion).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='forum_read_cursors'`).Scan(&cursors); err != nil {
		t.Fatal(err)
	}
	if applied != 1 || cursors != 1 {
		t.Fatalf("0064 ledger rows %d, read cursor table %d", applied, cursors)
	}
	seeds := func(t *testing.T, ws string) map[string]store.ForumSubforum {
		t.Helper()
		page, err := st.ListForumSubforums(store.WithWorkspace(ctx, ws), store.ForumSubforumQuery{IncludeArchived: true})
		if err != nil {
			t.Fatal(err)
		}
		bySlug := map[string]store.ForumSubforum{}
		for _, subforum := range page.Subforums {
			if _, repeated := bySlug[subforum.Slug]; repeated {
				t.Fatalf("%s holds slug %s twice", ws, subforum.Slug)
			}
			bySlug[subforum.Slug] = subforum
		}
		for _, slug := range store.ForumDefaultSlugs {
			if bySlug[slug].ID != store.ForumDefaultSubforumIDs[slug] {
				t.Fatalf("%s lacks default %s: %+v", ws, slug, page.Subforums)
			}
		}
		if len(bySlug) != 4 {
			t.Fatalf("%s holds %d sub-forums", ws, len(bySlug))
		}
		return bySlug
	}
	kept := seeds(t, customized)
	if kept["product"].Name != renamed || kept["observations"].MaxAgentRounds != rounds || !kept["general"].Archived() {
		t.Fatalf("the replay reset a customized default: %+v", kept)
	}
	if restored := seeds(t, partial); restored["architecture"].Name != "Architecture" || restored["architecture"].MaxAgentRounds != 3 {
		t.Fatalf("the replay did not restore the missing default: %+v", restored)
	}
	if fresh := seeds(t, bare); fresh["observations"].MaxAgentRounds != 1 || fresh["product"].HumansOnly {
		t.Fatalf("the replay seeded %+v", fresh)
	}
	created := "forum-created-" + core.NewTaskID()
	if _, err := st.CreateWorkspace(store.WithWorkspace(ctx, created), created, created, &config.Config{Workspace: created}); err != nil {
		t.Fatal(err)
	}
	seeds(t, created)
	if _, err := st.CreateWorkspace(store.WithWorkspace(ctx, created), created, created, &config.Config{Workspace: created}); !errors.Is(err, store.ErrWorkspaceConflict) {
		t.Fatalf("a duplicate create err=%v", err)
	}
	seeds(t, created)
	bootstrapped := "forum-bootstrap-" + core.NewTaskID()
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, bootstrapped), &config.Config{Workspace: bootstrapped}); err != nil {
		t.Fatal(err)
	}
	seeds(t, bootstrapped)
}
