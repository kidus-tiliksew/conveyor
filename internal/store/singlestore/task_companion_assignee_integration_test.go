package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestTaskCompanionAssigneeMigrationIntegration proves migration 0066
// (component-task-lifecycle invariant 26; component-persistence v118
// invariant 32). A fresh start has the nullable tasks.assignee_companion_id
// column and one ledger row. An upgrade from a schema without the column adds
// it. A start that stopped after the column add and before the ledger row,
// and two starts at once, apply 0066 once and keep stored rows.
func TestTaskCompanionAssigneeMigrationIntegration(t *testing.T) {
	st := openOwnedStore(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	state := func(t *testing.T) (columns, applied int) {
		t.Helper()
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='tasks' AND column_name='assignee_companion_id' AND is_nullable='YES'`).Scan(&columns); err != nil {
			t.Fatal(err)
		}
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, taskCompanionAssigneeMigrationVersion).Scan(&applied); err != nil {
			t.Fatal(err)
		}
		return columns, applied
	}
	if columns, applied := state(t); columns != 1 || applied != 1 {
		t.Fatalf("fresh start: column %d, ledger rows %d", columns, applied)
	}
	migrateTwice := func(t *testing.T) {
		t.Helper()
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- st.migrate(ctx) }()
		}
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	}
	// Fixture setup below changes the schema and ledger directly, as a
	// binary before 0066 and an interrupted start would leave them.
	for _, statement := range []string{
		`DELETE FROM conveyor_singlestore_migrations WHERE version=66`,
		`ALTER TABLE tasks DROP COLUMN assignee_companion_id`,
	} {
		if _, err := st.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	migrateTwice(t)
	if columns, applied := state(t); columns != 1 || applied != 1 {
		t.Fatalf("upgrade: column %d, ledger rows %d", columns, applied)
	}
	if _, err := st.db.ExecContext(ctx, `INSERT INTO workspaces (id, name, config_yaml) VALUES ('assignee-migration', 'assignee-migration', '')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM conveyor_singlestore_migrations WHERE version=66`); err != nil {
		t.Fatal(err)
	}
	migrateTwice(t)
	if columns, applied := state(t); columns != 1 || applied != 1 {
		t.Fatalf("interrupted start with the column present: column %d, ledger rows %d", columns, applied)
	}
	var workspaces int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspaces WHERE id='assignee-migration'`).Scan(&workspaces); err != nil || workspaces != 1 {
		t.Fatalf("replay changed stored rows: %d, %v", workspaces, err)
	}
}
