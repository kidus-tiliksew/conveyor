package singlestore

import (
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"testing"
)

func TestRepositoryInstallMigrationBackfillAndRetryIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	// Recreate the pre-migration shape only in this package's isolated test DB.
	for _, query := range []string{
		`DELETE FROM conveyor_singlestore_migrations WHERE version=2`,
		`ALTER TABLE repos DROP COLUMN install_conveyor`,
		`INSERT INTO repos(workspace_id,name,url,github_slug,default_base) VALUES('legacy-install','repo','https://example.test/repo','','main')`,
	} {
		if _, err := st.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := st.db.QueryRowContext(ctx, `SELECT install_conveyor FROM repos WHERE workspace_id='legacy-install' AND name='repo'`).Scan(&enabled); err != nil || enabled {
		t.Fatalf("legacy row enabled=%v error=%v", enabled, err)
	}
	// Model a crash after DDL and a later write, before recording migration 2.
	for _, query := range []string{
		`UPDATE repos SET install_conveyor=true WHERE workspace_id='legacy-install' AND name='repo'`,
		`DELETE FROM conveyor_singlestore_migrations WHERE version=2`,
	} {
		if _, err := st.db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, `SELECT install_conveyor FROM repos WHERE workspace_id='legacy-install' AND name='repo'`).Scan(&enabled); err != nil || !enabled {
		t.Fatalf("retry lost explicit on: enabled=%v error=%v", enabled, err)
	}
}

// A configuration carrying a legacy true, through bootstrap, workspace
// creation, or an update, stores false in the retained column and no
// install_conveyor in the stored document or any read (component-http-api
// invariant 31).
func TestRepositoryInstallColumnIntegration(t *testing.T) {
	st := integrationStore(t)
	system := store.WithActor(t.Context(), store.SystemActor())
	legacyRepos := func() []config.Repo {
		return []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main", InstallConveyor: config.InstallSwitch(true)}}
	}
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "install-columns"), &config.Config{Workspace: "install-columns", Repos: legacyRepos()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateWorkspace(store.WithWorkspace(system, "install-created"), "install-created", "Install Created", &config.Config{Workspace: "install-created", Repos: legacyRepos()}); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"install-columns", "install-created"} {
		ctx := store.WithWorkspace(system, workspace)
		assertSingleStoreInstallStored(t, st, workspace)
		for _, choice := range []*bool{config.InstallSwitch(true), config.InstallSwitch(false), nil} {
			doc, err := st.WorkspaceConfig(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Document.Repos[0].InstallConveyor != nil {
				t.Fatalf("%s read returned an install opt-in", workspace)
			}
			cfg := &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main", InstallConveyor: choice}}}
			receipt, err := st.UpdateWorkspaceConfig(ctx, doc.Version, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Document.Repos[0].InstallConveyor != nil {
				t.Fatalf("%s receipt returned an install opt-in", workspace)
			}
			assertSingleStoreInstallStored(t, st, workspace)
		}
		runtime, err := st.RuntimeConfig(ctx, &config.Config{Workspace: workspace, Database: config.Database{Backend: "singlestore"}})
		if err != nil {
			t.Fatal(err)
		}
		if runtime.Repos[0].InstallConveyor != nil {
			t.Fatalf("%s runtime returned an install opt-in", workspace)
		}
	}
	// A stored document an earlier release wrote with true reads without it.
	if _, err := st.db.ExecContext(system, "UPDATE workspaces SET config_yaml=REPLACE(config_yaml, 'base: main', 'base: main\n      install_conveyor: true') WHERE id='install-created'"); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := st.db.QueryRowContext(system, `SELECT config_yaml FROM workspaces WHERE id='install-created'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "install_conveyor: true") {
		t.Fatalf("fixture did not seed the legacy value:\n%s", stored)
	}
	doc, err := st.WorkspaceConfig(store.WithWorkspace(system, "install-created"))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Document.Repos[0].InstallConveyor != nil {
		t.Fatal("legacy stored true was read back")
	}
}

func assertSingleStoreInstallStored(t *testing.T, st *Store, workspace string) {
	t.Helper()
	var enabled bool
	if err := st.db.QueryRowContext(t.Context(), `SELECT install_conveyor FROM repos WHERE workspace_id=? AND name='repo'`, workspace).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatalf("%s repository column stored true", workspace)
	}
	var stored string
	if err := st.db.QueryRowContext(t.Context(), `SELECT config_yaml FROM workspaces WHERE id=?`, workspace).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "install_conveyor") {
		t.Fatalf("%s stored document carries install_conveyor:\n%s", workspace, stored)
	}
}
