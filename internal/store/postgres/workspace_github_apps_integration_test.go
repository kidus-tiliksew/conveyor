package postgres

import (
	"bytes"
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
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
	st := newIdentityIntegrationStore(t, 0)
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
	rows, err := st.pool.Query(ctx, `SELECT kind,actor_id,payload_json FROM events WHERE workspace_id=$1 AND kind LIKE 'workspace.github_app_%' ORDER BY id`, workspace)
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
	if err = st.pool.QueryRow(ctx, `SELECT private_key_nonce,private_key_ciphertext FROM workspace_github_apps WHERE workspace_id=$1`, workspace).Scan(&nonce, &ciphertext); err != nil {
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
	replayed, err := st.pool.Exec(target, `UPDATE workspace_github_apps SET private_key_nonce=$2,private_key_ciphertext=$3 WHERE workspace_id=$1`, other, nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.RowsAffected() != 1 {
		t.Fatalf("replay ciphertext: rows=%d, want 1", replayed.RowsAffected())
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
			tag, err := st.pool.Exec(target, `UPDATE workspace_github_apps SET private_key_nonce=$2,private_key_ciphertext=$3,installation_events=$4 WHERE workspace_id=$1`, other, nonce, sealed.Seal(nil, nonce, []byte(key), []byte("workspace-app:"+other)), events)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("seed the App row: rows=%d err=%v", tag.RowsAffected(), err)
			}
		})
	})
}

// DEC-59 clause 2; req-delivery-and-forge AC-1.11: an App key sealed before
// the encryption identifiers were renamed decrypts unchanged.
func TestWorkspaceGitHubAppLegacyCiphertextIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), storetest.LegacyGitHubAppKeyFixture.Workspace)
	storetest.RunLegacyGitHubAppKeyRecovery(t, st, ctx, func(t *testing.T, workspace string, nonce, ciphertext []byte) error {
		t.Helper()
		tag, err := st.pool.Exec(ctx, `UPDATE workspace_github_apps SET private_key_nonce=$2,private_key_ciphertext=$3 WHERE workspace_id=$1`, workspace, nonce, ciphertext)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			t.Fatalf("seed legacy App key row: rows=%d", tag.RowsAffected())
		}
		return nil
	})
}
func TestWorkspaceGitHubAppMigrationGuard(t *testing.T) {
	// The embedded-version guard and the full migration run prove version 123.
	st := newIdentityIntegrationStore(t, 0)
	var exists bool
	if err := st.pool.QueryRow(store.WithActor(t.Context(), store.SystemActor()), `SELECT to_regclass('workspace_github_apps') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		t.Fatal("app migration missing")
	}

	// The upgrade runs on a schema of its own: a row stored by the previous
	// release keeps every value, and its events are unknown, not empty.
	const version = 206
	old := newIdentityIntegrationStore(t, version-1)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "app-upgrade")
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := old.pool.Exec(ctx, statement, args...); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	columns := func() (count int) {
		t.Helper()
		if err := old.pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='workspace_github_apps' AND column_name IN ('installation_events','pending_installation_id')`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if columns() != 0 {
		t.Fatal("the previous schema already holds the new columns")
	}
	if _, err := old.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "app-upgrade"}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workspace_github_apps (workspace_id,app_id,app_slug,client_id,private_key_nonce,private_key_ciphertext,installation_id,installation_account,connected_by,connected_at,installation_recorded_at) VALUES ('app-upgrade',41,'upgrade-fixture','client',$1,$2,12,'org','system','2026-12-01T10:00:00Z','2026-12-01T10:01:00Z')`, bytes.Repeat([]byte{7}, 12), []byte("sealed-before-the-upgrade"))
	row := func() (raw string) {
		t.Helper()
		if err := old.pool.QueryRow(ctx, `SELECT (to_jsonb(a)-'installation_events'-'pending_installation_id')::text FROM workspace_github_apps a WHERE workspace_id='app-upgrade'`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	before := row()
	requireApp := func(st *Store, label string, events []string) {
		t.Helper()
		status, err := st.GetWorkspaceGitHubAppStatus(ctx, "app-upgrade")
		if err != nil || !status.Connected || status.AppID != 41 || status.InstallationID != 12 || status.InstallationAccount != "org" || !reflect.DeepEqual(status.InstallationEvents, events) {
			t.Fatalf("%s: status=%+v err=%v, want events %#v", label, status, err, events)
		}
		if after := row(); after != before {
			t.Fatalf("%s: row=%s, want %s", label, after, before)
		}
	}
	if err := migrateControlPlaneToVersion(ctx, old.pool, 0); err != nil {
		t.Fatal(err)
	}
	if columns() != 2 {
		t.Fatal("the upgrade did not add both columns")
	}
	requireApp(old, "upgrade", nil)
	status, err := old.GetWorkspaceGitHubAppStatus(ctx, "app-upgrade")
	if err != nil {
		t.Fatal(err)
	}
	facts := core.GitHubInstallationFacts{AppID: 41, ConnectedAt: status.ConnectedAt, InstallationID: 12, Events: []string{"deployment_status"}}
	if err := old.RecordGitHubInstallationFacts(ctx, "app-upgrade", facts); err != nil {
		t.Fatal(err)
	}
	// A restart runs the migrations again and keeps the new values.
	if err := migrateControlPlaneToVersion(ctx, old.pool, 0); err != nil {
		t.Fatal(err)
	}
	requireApp(newStore(old.pool), "restart", []string{"deployment_status"})
}

// TestWebhookConnectionRace runs a replacement and a delivery against each
// other on the workspace lock, with every wait read from the server's lock view.
func TestWebhookConnectionRace(t *testing.T) {
	st := conformanceStore(t)
	ctx, cancel := context.WithTimeout(store.WithActor(t.Context(), store.SystemActor()), time.Minute)
	t.Cleanup(cancel)
	race := &decisionClockRace{st: st, ctx: ctx}
	storetest.RunWebhookConnectionRace(t, storetest.WebhookConnectionRace{
		Fixture: storetest.Fixture{Backend: st, Context: ctx, Workspace: "hook-race-" + strings.ToLower(core.NewTaskID())},
		Hold: func(t *testing.T, workspace string, connectedAt time.Time) storetest.WebhookConnectionHold {
			t.Helper()
			tx, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			var held string
			if err = tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, workspace).Scan(&held); err != nil {
				t.Fatal(err)
			}
			if !connectedAt.IsZero() {
				if tag, err := tx.Exec(ctx, `UPDATE workspace_github_apps SET connected_at=$2 WHERE workspace_id=$1`, workspace, connectedAt); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("stage the connection: rows=%d err=%v", tag.RowsAffected(), err)
				}
			}
			holder := tx.Conn().PgConn().PID()
			return storetest.WebhookConnectionHold{
				Blocked: func(call func() error) func() error {
					t.Helper()
					done := race.start(call)
					waiter := race.awaitBlockedBy(t, holder, "SELECT id FROM workspaces WHERE id=$1 FOR UPDATE", done)
					t.Logf("backend %d waits for the workspace lock that backend %d holds", waiter, holder)
					return func() error { return race.finish(t, done, "the waiting call") }
				},
				Commit: func() {
					t.Helper()
					if err := tx.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				},
			}
		},
		Mark: func(t *testing.T, workspace, deliveryID string) *time.Time {
			t.Helper()
			var mark *time.Time
			if err := st.pool.QueryRow(ctx, `SELECT verified_connected_at FROM github_webhook_deliveries WHERE workspace_id=$1 AND delivery_id=$2`, workspace, deliveryID).Scan(&mark); err != nil {
				t.Fatal(err)
			}
			return mark
		},
	})
}

// TestWebhookConnectionUpgrade upgrades a schema of its own from the previous
// release.
func TestWebhookConnectionUpgrade(t *testing.T) {
	const version = 210
	const workspace = "hook-upgrade"
	st := newIdentityIntegrationStore(t, version-1)
	st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{47}, 32))
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StoreWorkspaceGitHubApp(ctx, workspace, core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "upgrade-fixture", ClientID: "client"}, PrivateKey: "upgrade-app-private-key-material", WebhookSecret: "upgrade-webhook-secret-material"}); err != nil {
		t.Fatal(err)
	}
	columns := func() (count int) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='github_webhook_deliveries' AND column_name='verified_connected_at'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if columns() != 0 {
		t.Fatal("the previous schema already holds the new column")
	}
	storetest.RunWebhookConnectionUpgrade(t, storetest.WebhookConnectionUpgrade{
		Fixture: storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace},
		Insert: func(t *testing.T, workspace, deliveryID string, receivedAt time.Time) {
			t.Helper()
			if _, err := st.pool.Exec(ctx, `INSERT INTO github_webhook_deliveries (workspace_id,delivery_id,event,received_at) VALUES ($1,$2,'pull_request',$3)`, workspace, deliveryID, receivedAt); err != nil {
				t.Fatal(err)
			}
		},
		Migrate: func(t *testing.T) {
			t.Helper()
			if err := migrateControlPlaneToVersion(ctx, st.pool, 0); err != nil {
				t.Fatal(err)
			}
			if columns() != 1 {
				t.Fatal("the upgrade did not add the column")
			}
		},
		Marks: func(t *testing.T, workspace string) map[string]*time.Time {
			t.Helper()
			rows, err := st.pool.Query(ctx, `SELECT delivery_id,verified_connected_at FROM github_webhook_deliveries WHERE workspace_id=$1`, workspace)
			if err != nil {
				t.Fatal(err)
			}
			marks := map[string]*time.Time{}
			var id string
			var mark *time.Time
			if _, err = pgx.ForEachRow(rows, []any{&id, &mark}, func() error { marks[id] = mark; return nil }); err != nil {
				t.Fatal(err)
			}
			return marks
		},
	})
}
