package singlestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceGitHubAppEncryptedLedgerIntegration(t *testing.T) {
	st := integrationStore(t)
	workspace := "app-ledger-" + core.NewTaskID()
	actor := store.WithActor(t.Context(), store.SystemActor())
	ctx := store.WithWorkspace(actor, workspace)
	cfg := &config.Config{Workspace: workspace}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	storetest.RunGitHubAppConformance(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg})
	owner, err := st.VerifyPersonalAccessToken(ctx, "conformance-bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.db.QueryContext(ctx, `SELECT kind,actor_id,payload_json FROM events_columnstore WHERE workspace_id=? AND kind LIKE 'workspace.github_app_%' ORDER BY id`, workspace)
	if err != nil {
		t.Fatal(err)
	}
	var events []core.Event
	for rows.Next() {
		var e core.Event
		if err := rows.Scan(&e.Kind, &e.ActorID, &e.Payload); err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	storetest.AssertGitHubAppEvents(t, events, workspace, store.UserActorID(owner.ID))
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "cipher-fixture", ClientID: "client"}, PrivateKey: "database-encrypted-app-private-material"}
	if _, err = st.StoreWorkspaceGitHubApp(ctx, workspace, app); err != nil {
		t.Fatal(err)
	}
	var nonce, ciphertext []byte
	if err = st.db.QueryRowContext(ctx, `SELECT private_key_nonce,private_key_ciphertext FROM workspace_github_apps WHERE workspace_id=?`, workspace).Scan(&nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	if len(nonce) != 12 || bytes.Contains(ciphertext, []byte(app.PrivateKey)) {
		t.Fatal("app row is not encrypted")
	}
	// Replaying ciphertext in another workspace must fail authentication.
	other := workspace + "-other"
	target := store.WithWorkspace(actor, other)
	if _, err = st.BootstrapWorkspaceConfig(target, &config.Config{Workspace: other}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.StoreWorkspaceGitHubApp(target, other, app); err != nil {
		t.Fatal(err)
	}
	// The target reads its own key first, so the refusal below comes from the
	// replayed bytes and not from the binding or the row.
	if own, err := st.GetWorkspaceGitHubAppForUse(target, other); err != nil || own.PrivateKey != app.PrivateKey {
		t.Fatalf("target key before the replay: err=%v", err)
	}
	replayed, err := st.db.ExecContext(target, `UPDATE workspace_github_apps SET private_key_nonce=?,private_key_ciphertext=? WHERE workspace_id=?`, nonce, ciphertext, other)
	if err != nil {
		t.Fatal(err)
	}
	if rows, rowsErr := replayed.RowsAffected(); rowsErr != nil || rows != 1 {
		t.Fatalf("replay ciphertext: rows=%d err=%v, want 1", rows, rowsErr)
	}
	if _, err = st.GetWorkspaceGitHubAppForUse(target, other); !errors.Is(err, store.ErrGitHubAppKeyDecrypt) {
		t.Fatalf("cross-workspace ciphertext replay: err=%v, want %v", err, store.ErrGitHubAppKeyDecrypt)
	}
	t.Run("UnreadableEvents", func(t *testing.T) {
		storetest.RunUnreadableInstallationEvents(t, st, target, other, func(t *testing.T, key, events string) {
			t.Helper()
			sealed, err := st.gitHubAppKeyAEAD()
			if err != nil {
				t.Fatal(err)
			}
			result, err := st.db.ExecContext(target, `UPDATE workspace_github_apps SET private_key_nonce=?,private_key_ciphertext=?,installation_events=? WHERE workspace_id=?`, nonce, sealed.Seal(nil, nonce, []byte(key), []byte("workspace-app:"+other)), events, other)
			if err != nil {
				t.Fatal(err)
			}
			if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
				t.Fatalf("seed the App row: rows=%d err=%v", rows, rowsErr)
			}
		})
	})
	t.Run("Upgrade", func(t *testing.T) { runGitHubInstallationEventsUpgrade(t, st, ctx, workspace) })
}

// runGitHubInstallationEventsUpgrade takes a stored App back to the previous
// schema and runs the real migration from each point an interrupted start can
// leave: no column, one column, and both columns without the version record.
func runGitHubInstallationEventsUpgrade(t *testing.T, st *Store, ctx context.Context, workspace string) {
	const version = githubInstallationEventsMigrationVersion
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	// The database is shared, so a failed case must not leave it on the
	// previous schema.
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration %d: %v", version, err)
		}
	})
	installed, err := st.RecordWorkspaceGitHubAppInstallation(ctx, workspace, 41, 12, "org")
	if err != nil {
		t.Fatal(err)
	}
	facts := core.GitHubInstallationFacts{AppID: 41, ConnectedAt: installed.ConnectedAt, InstallationID: 12, Events: []string{"deployment_status"}}
	// row is every column the previous release stored, sealed key included.
	row := func() (raw string) {
		t.Helper()
		if err := st.db.QueryRowContext(ctx, `SELECT CONCAT_WS('|',workspace_id,app_id,app_slug,client_id,HEX(private_key_nonce),HEX(private_key_ciphertext),installation_id,installation_account,connected_by,connected_at,installation_recorded_at) FROM workspace_github_apps WHERE workspace_id=?`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := row()
	requireApp := func(label string, events []string) {
		t.Helper()
		for _, column := range githubInstallationEventsColumns {
			if exists, err := st.columnExists(ctx, column.table, column.name); err != nil || !exists {
				t.Fatalf("%s: %s exists=%t err=%v", label, column.name, exists, err)
			}
		}
		var ledger int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, version).Scan(&ledger); err != nil || ledger != 1 {
			t.Fatalf("%s: ledger rows=%d err=%v, want 1", label, ledger, err)
		}
		status, err := st.GetWorkspaceGitHubAppStatus(ctx, workspace)
		if err != nil || !status.Connected || status.InstallationID != 12 || status.InstallationAccount != "org" || !reflect.DeepEqual(status.InstallationEvents, events) {
			t.Fatalf("%s: status=%+v err=%v, want events %#v", label, status, err, events)
		}
		if after := row(); after != before {
			t.Fatalf("%s: the stored row changed", label)
		}
	}
	for _, c := range []struct {
		name    string
		dropped []nullableColumn
		// kept is what the events read as right after the migration.
		kept []string
	}{
		{"no column", githubInstallationEventsColumns, nil},
		{"after one column", githubInstallationEventsColumns[1:], facts.Events},
		{"after both columns", nil, facts.Events},
	} {
		if err := st.RecordGitHubInstallationFacts(ctx, workspace, facts); err != nil {
			t.Fatal(err)
		}
		requireApp(c.name+": before", facts.Events)
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=?`, version)
		for _, column := range c.dropped {
			exec(`ALTER TABLE ` + column.table + ` DROP COLUMN ` + column.name)
			if exists, err := st.columnExists(ctx, column.table, column.name); err != nil || exists {
				t.Fatalf("%s: %s exists=%t err=%v after the drop", c.name, column.name, exists, err)
			}
		}
		if err := st.migrate(ctx); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		requireApp(c.name, c.kept)
		written := facts
		written.Events = []string{}
		if err := st.RecordGitHubInstallationFacts(ctx, workspace, written); err != nil {
			t.Fatal(err)
		}
		// An ordinary restart finds the version recorded and changes nothing.
		if err := st.migrate(ctx); err != nil {
			t.Fatalf("%s: restart: %v", c.name, err)
		}
		requireApp(c.name+": restart", []string{})
	}
}

// DEC-59 clause 2; req-delivery-and-forge AC-1.11: an App key sealed before
// the encryption identifiers were renamed decrypts unchanged.
func TestWorkspaceGitHubAppLegacyCiphertextIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), storetest.LegacyGitHubAppKeyFixture.Workspace)
	storetest.RunLegacyGitHubAppKeyRecovery(t, st, ctx, func(t *testing.T, workspace string, nonce, ciphertext []byte) error {
		t.Helper()
		result, err := st.db.ExecContext(ctx, `UPDATE workspace_github_apps SET private_key_nonce=?,private_key_ciphertext=? WHERE workspace_id=?`, nonce, ciphertext, workspace)
		if err != nil {
			return err
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			t.Fatalf("seed legacy App key row: rows=%d err=%v", rows, rowsErr)
		}
		return nil
	})
}
func TestWorkspaceGitHubAppMigrationGuard(t *testing.T) {
	content, err := migrationFiles.ReadFile("migrations/0003_workspace_github_apps.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(content, []byte("CREATE ROWSTORE TABLE IF NOT EXISTS workspace_github_apps")) {
		t.Fatal("restart-safe app migration absent")
	}
	files, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, file := range files {
		if file.version == 3 {
			found = true
			if file.name != "0003_workspace_github_apps.sql" {
				t.Fatal("app migration version reused")
			}
		}
	}
	if !found {
		t.Fatal("app migration missing")
	}

}

// TestWebhookConnectionRace runs a replacement and a delivery against each
// other on the workspace row, with every wait read from the server's own view.
func TestWebhookConnectionRace(t *testing.T) {
	st := integrationStore(t)
	base, cancelAll := context.WithTimeout(store.WithActor(t.Context(), store.SystemActor()), 2*time.Minute)
	t.Cleanup(cancelAll)
	step := lockOrderStep{name: "workspace lock", statement: []string{"SELECT id FROM workspaces WHERE id=", "FOR UPDATE"}}
	storetest.RunWebhookConnectionRace(t, storetest.WebhookConnectionRace{
		Fixture: storetest.Fixture{Backend: st, Context: base, Workspace: "hook-race-" + strings.ToLower(core.NewTaskID())},
		Hold: func(t *testing.T, workspace string, connectedAt time.Time) storetest.WebhookConnectionHold {
			t.Helper()
			ctx, cancel := context.WithCancel(base)
			t.Cleanup(cancel)
			c := &lockOrderCase{T: t, ctx: ctx, cancel: cancel, st: st}
			tx, id := c.session()
			var held string
			c.must("hold the workspace", tx.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE id=? FOR UPDATE`, workspace).Scan(&held))
			if !connectedAt.IsZero() {
				staged, err := tx.ExecContext(ctx, `UPDATE workspace_github_apps SET connected_at=? WHERE workspace_id=?`, connectedAt.UTC(), workspace)
				c.must("stage the connection", err)
				if rows, err := staged.RowsAffected(); err != nil || rows != 1 {
					t.Fatalf("stage the connection: rows=%d err=%v", rows, err)
				}
			}
			return storetest.WebhookConnectionHold{
				Blocked: func(run func() error) func() error {
					t.Helper()
					call := c.start("the waiting call", func(context.Context, *Store) error { return run() })
					c.awaitWait(call, id, step)
					t.Logf("session %d waits for the workspace lock that session %d holds", call.session, id)
					return func() error { return c.awaitDone(call) }
				},
				Commit: func() { t.Helper(); c.must("commit the holder", tx.Commit()) },
			}
		},
		Mark: func(t *testing.T, workspace, deliveryID string) *time.Time {
			t.Helper()
			var mark sql.NullTime
			if err := st.db.QueryRowContext(base, `SELECT verified_connected_at FROM github_webhook_deliveries WHERE workspace_id=? AND delivery_id=?`, workspace, deliveryID).Scan(&mark); err != nil {
				t.Fatal(err)
			}
			if !mark.Valid {
				return nil
			}
			return &mark.Time
		},
	})
}

// TestWebhookConnectionUpgrade runs the real migration from each point that an
// interrupted start can leave: no column, the column without marks, and marks
// without the version record.
func TestWebhookConnectionUpgrade(t *testing.T) {
	const version = webhookDeliveryConnectionMigrationVersion
	column := webhookDeliveryConnectionColumn
	st := integrationStore(t)
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{47}, 32))
	system := store.WithActor(t.Context(), store.SystemActor())
	exec := func(t *testing.T, statement string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(system, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	requireColumn := func(t *testing.T, want bool) {
		t.Helper()
		if exists, err := st.columnExists(system, column.table, column.name); err != nil || exists != want {
			t.Fatalf("%s exists=%t err=%v, want %t", column.name, exists, err, want)
		}
	}
	// The database is shared, so a failed case must not leave it on the previous
	// schema.
	t.Cleanup(func() {
		if err := st.migrate(store.WithActor(context.Background(), store.SystemActor())); err != nil {
			t.Errorf("restore migration %d: %v", version, err)
		}
	})
	for _, c := range []struct{ name, workspace string }{
		{"no column", "hook-upgrade-none"},
		{"after the column", "hook-upgrade-column"},
		{"after the marks", "hook-upgrade-marks"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := store.WithWorkspace(system, c.workspace)
			if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: c.workspace}); err != nil {
				t.Fatal(err)
			}
			app, err := st.StoreWorkspaceGitHubApp(ctx, c.workspace, core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "upgrade-fixture", ClientID: "client"}, PrivateKey: "upgrade-app-private-key-material", WebhookSecret: "upgrade-webhook-secret-material"})
			if err != nil {
				t.Fatal(err)
			}
			exec(t, `DELETE FROM conveyor_singlestore_migrations WHERE version=?`, version)
			if c.name == "no column" {
				exec(t, `ALTER TABLE `+column.table+` DROP COLUMN `+column.name)
			}
			requireColumn(t, c.name != "no column")
			interrupted := c.name == "after the marks"
			storetest.RunWebhookConnectionUpgrade(t, storetest.WebhookConnectionUpgrade{
				Fixture: storetest.Fixture{Backend: st, Context: ctx, Workspace: c.workspace},
				Insert: func(t *testing.T, workspace, deliveryID string, receivedAt time.Time) {
					t.Helper()
					exec(t, `INSERT INTO github_webhook_deliveries (workspace_id,delivery_id,event,received_at) VALUES (?,?,'pull_request',?)`, workspace, deliveryID, receivedAt.UTC())
				},
				Migrate: func(t *testing.T) {
					t.Helper()
					kept := "kept-" + c.workspace
					if interrupted {
						// The earlier start already ran the marking step. It also
						// left a mark that the repeated step must not change.
						interrupted = false
						if err := st.migrateWebhookDeliveryConnection(ctx); err != nil {
							t.Fatal(err)
						}
						exec(t, `INSERT INTO github_webhook_deliveries (workspace_id,delivery_id,event,received_at,verified_connected_at) VALUES (?,?,'pull_request',?,?)`, kept, "marked", app.ConnectedAt.UTC(), app.ConnectedAt.Add(-time.Hour).UTC())
						exec(t, `INSERT INTO workspace_github_apps (workspace_id,app_id,app_slug,client_id,private_key_nonce,private_key_ciphertext,connected_by,connected_at) SELECT ?,app_id,app_slug,client_id,private_key_nonce,private_key_ciphertext,connected_by,connected_at FROM workspace_github_apps WHERE workspace_id=?`, kept, c.workspace)
						defer func() {
							var mark time.Time
							if err := st.db.QueryRowContext(ctx, `SELECT verified_connected_at FROM github_webhook_deliveries WHERE workspace_id=?`, kept).Scan(&mark); err != nil || !mark.Equal(app.ConnectedAt.Add(-time.Hour)) {
								t.Errorf("a stored mark became %s err=%v, want %s", mark, err, app.ConnectedAt.Add(-time.Hour))
							}
						}()
					}
					if err := st.migrate(ctx); err != nil {
						t.Fatal(err)
					}
					requireColumn(t, true)
					var ledger int
					if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conveyor_singlestore_migrations WHERE version=?`, version).Scan(&ledger); err != nil || ledger != 1 {
						t.Fatalf("ledger rows=%d err=%v, want 1", ledger, err)
					}
				},
				Marks: func(t *testing.T, workspace string) map[string]*time.Time {
					t.Helper()
					rows, err := st.db.QueryContext(ctx, `SELECT delivery_id,verified_connected_at FROM github_webhook_deliveries WHERE workspace_id=?`, workspace)
					if err != nil {
						t.Fatal(err)
					}
					defer rows.Close()
					marks := map[string]*time.Time{}
					for rows.Next() {
						var id string
						var mark sql.NullTime
						if err := rows.Scan(&id, &mark); err != nil {
							t.Fatal(err)
						}
						marks[id] = nil
						if mark.Valid {
							marks[id] = &mark.Time
						}
					}
					if err := rows.Err(); err != nil {
						t.Fatal(err)
					}
					return marks
				},
			})
		})
	}
}
