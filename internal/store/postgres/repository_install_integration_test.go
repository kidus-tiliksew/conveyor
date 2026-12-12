package postgres

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestRepositoryInstallColumnAndBackfillIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 121)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "install-backfill")
	legacy := "workspace: install-backfill\nrepos:\n  - name: repo\n    url: https://example.test/repo\n    base: main\n"
	if _, err := st.pool.Exec(ctx, `INSERT INTO workspaces(id,name,config_yaml) VALUES($1,$1,$2)`, "install-backfill", legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO repos(workspace_id,name,url,default_base) VALUES($1,'repo','https://example.test/repo','main')`, "install-backfill"); err != nil {
		t.Fatal(err)
	}
	if err := migrateControlPlaneToVersion(ctx, st.pool, 122); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := st.pool.QueryRow(ctx, `SELECT install_conveyor FROM repos WHERE workspace_id=$1 AND name='repo'`, "install-backfill").Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("migration enabled existing repository")
	}
	doc, err := st.WorkspaceConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Document.Repos[0].InstallConveyor != nil {
		t.Fatal("legacy YAML read returned an install opt-in")
	}
	// The retained column stays false whatever the incoming configuration
	// carries, and the stored document holds no opt-in (component-http-api
	// invariant 31).
	for _, choice := range []*bool{config.InstallSwitch(true), config.InstallSwitch(false), nil} {
		cfg := &config.Config{Workspace: "install-backfill", Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main", InstallConveyor: choice}}}
		receipt, err := st.UpdateWorkspaceConfig(ctx, doc.Version, cfg)
		if err != nil {
			t.Fatal(err)
		}
		doc = receipt.VersionedDocument
		if doc.Document.Repos[0].InstallConveyor != nil {
			t.Fatalf("receipt returned an install opt-in: %+v", doc.Document.Repos[0])
		}
		assertPostgresInstallColumnFalse(t, st, "install-backfill")
	}
}

// A configuration carrying a legacy true, through bootstrap, workspace
// creation, or an update, stores false in the retained column and no
// install_conveyor in the stored document or any read.
func TestRepositoryInstallLegacyTrueStoresFalseIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	system := store.WithActor(t.Context(), store.SystemActor())
	legacyRepos := func() []config.Repo {
		return []config.Repo{{Name: "repo", URL: "https://example.test/repo.git", Base: "main", InstallConveyor: config.InstallSwitch(true)}}
	}

	bootstrap := isolationConfig("install-bootstrap")
	bootstrap.Repos = legacyRepos()
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "install-bootstrap"), bootstrap); err != nil {
		t.Fatal(err)
	}
	created := isolationConfig("install-created")
	created.Repos = legacyRepos()
	if _, err := st.CreateWorkspace(store.WithWorkspace(system, "install-created"), "install-created", "Install Created", created); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{"install-bootstrap", "install-created"} {
		ctx := store.WithWorkspace(system, workspace)
		assertPostgresInstallColumnFalse(t, st, workspace)
		assertPostgresStoredDocumentHasNoOptIn(t, st, workspace)
		doc, err := st.WorkspaceConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		update := isolationConfig(workspace)
		update.Repos = legacyRepos()
		receipt, err := st.UpdateWorkspaceConfig(ctx, doc.Version, update)
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Document.Repos[0].InstallConveyor != nil {
			t.Fatalf("%s receipt returned an install opt-in", workspace)
		}
		assertPostgresInstallColumnFalse(t, st, workspace)
		assertPostgresStoredDocumentHasNoOptIn(t, st, workspace)
		runtime, err := st.RuntimeConfig(ctx, &config.Config{Workspace: workspace, Database: config.Database{Backend: "postgres"}})
		if err != nil {
			t.Fatal(err)
		}
		if runtime.Repos[0].InstallConveyor != nil {
			t.Fatalf("%s runtime returned an install opt-in", workspace)
		}
	}
	// A stored document an earlier release wrote with true reads without it.
	if _, err := st.pool.Exec(system, `UPDATE workspaces SET config_yaml=replace(config_yaml, 'base: main', E'base: main\n      install_conveyor: true') WHERE id='install-created'`); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := st.pool.QueryRow(system, `SELECT config_yaml FROM workspaces WHERE id='install-created'`).Scan(&stored); err != nil {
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

func assertPostgresInstallColumnFalse(t *testing.T, st *Store, workspace string) {
	t.Helper()
	var enabled bool
	if err := st.pool.QueryRow(t.Context(), `SELECT install_conveyor FROM repos WHERE workspace_id=$1 AND name='repo'`, workspace).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatalf("%s repository column stored true", workspace)
	}
}

func assertPostgresStoredDocumentHasNoOptIn(t *testing.T, st *Store, workspace string) {
	t.Helper()
	var stored string
	if err := st.pool.QueryRow(t.Context(), `SELECT config_yaml FROM workspaces WHERE id=$1`, workspace).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "install_conveyor") {
		t.Fatalf("%s stored document carries install_conveyor:\n%s", workspace, stored)
	}
}
