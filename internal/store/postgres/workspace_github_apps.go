package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"time"
)

// DEC-59; component-identity-membership. Mutations serialize on the workspace
// and append metadata-only events in the same transaction as encrypted storage.
// The two CASE expressions hide values held for an installation that setup has
// not recorded yet.
const appStatusColumns = `workspace_id,app_id,app_slug,client_id,COALESCE(installation_id,0),CASE WHEN pending_installation_id IS NULL THEN COALESCE(installation_account,'') ELSE '' END,connected_by,connected_at,installation_recorded_at,CASE WHEN pending_installation_id IS NULL THEN installation_events END`

type appScanner interface{ Scan(...any) error }

func scanAppStatus(row appScanner) (core.WorkspaceGitHubAppStatus, error) {
	r, events, err := scanAppRow(row)
	if err != nil {
		return r, err
	}
	if r.InstallationEvents, err = store.DecodeGitHubInstallationEvents(events); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	return r, nil
}

// scanAppRow leaves the events in their stored form, for a caller that does
// not need them.
func scanAppRow(row appScanner) (core.WorkspaceGitHubAppStatus, *string, error) {
	var r core.WorkspaceGitHubAppStatus
	var at sql.NullTime
	var events *string
	err := row.Scan(&r.WorkspaceID, &r.AppID, &r.AppSlug, &r.ClientID, &r.InstallationID, &r.InstallationAccount, &r.ConnectedBy, &r.ConnectedAt, &at, &events)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil, store.ErrNotFound
	}
	if err != nil {
		return r, nil, translateBackendConflict(err)
	}
	r.Connected = true
	if at.Valid {
		r.InstallationRecordedAt = &at.Time
	}
	return r, events, nil
}
func (s *Store) StoreWorkspaceGitHubApp(ctx context.Context, id string, app core.WorkspaceGitHubAppCredential) (core.WorkspaceGitHubAppStatus, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "StoreWorkspaceGitHubApp")
	if err := store.ValidateWorkspaceGitHubApp(id, app); err != nil {
		return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(err)
	}
	a, err := s.gitHubAppKeyAEAD()
	if err != nil {
		return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(err)
	}
	nonce := make([]byte, a.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(err)
	}
	ciphertext := a.Seal(nil, nonce, []byte(app.PrivateKey), []byte("workspace-app:"+id))
	result := core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: id, AppID: app.AppID, AppSlug: app.AppSlug, ClientID: app.ClientID, ConnectedBy: store.ActorFromContext(ctx).ID}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, id).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return store.ErrNotFound
			}
			return err
		}
		kind := "workspace.github_app_replaced"
		var replaced time.Time
		err := tx.QueryRow(ctx, `SELECT connected_at FROM workspace_github_apps WHERE workspace_id=$1`, id).Scan(&replaced)
		if errors.Is(err, pgx.ErrNoRows) {
			kind = "workspace.github_app_connected"
		} else if err != nil {
			return err
		}
		// The time is taken under the lock, so every delivery that an earlier
		// lock holder recorded is older than this connection.
		if result.ConnectedAt, err = store.NextGitHubAppConnectedAt(ctx, time.Now, replaced); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO workspace_github_apps (workspace_id,app_id,app_slug,client_id,private_key_nonce,private_key_ciphertext,connected_by,connected_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (workspace_id) DO UPDATE SET app_id=EXCLUDED.app_id,app_slug=EXCLUDED.app_slug,client_id=EXCLUDED.client_id,private_key_nonce=EXCLUDED.private_key_nonce,private_key_ciphertext=EXCLUDED.private_key_ciphertext,connected_by=EXCLUDED.connected_by,connected_at=EXCLUDED.connected_at,installation_id=NULL,installation_account=NULL,installation_recorded_at=NULL,installation_events=NULL,pending_installation_id=NULL`, id, app.AppID, app.AppSlug, app.ClientID, nonce, ciphertext, result.ConnectedBy, result.ConnectedAt)
		if err != nil {
			return err
		}
		// The conversion's webhook secret replaces the earlier App's; a
		// replacement without one removes it (component-identity-membership).
		if err := s.storeWebhookSecretTx(ctx, tx, id, app.WebhookSecret, result.ConnectedAt); err != nil {
			return err
		}
		return s.appendAppEvent(ctx, q, kind, result)
	})
	if err != nil {
		return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(err)
	}
	redact.RegisterSecret(app.PrivateKey, time.Time{})
	if app.WebhookSecret != "" {
		redact.RegisterSecret(app.WebhookSecret, time.Time{})
	}
	redact.BumpGitHubAppKeyGeneration()
	return result, nil
}
func (s *Store) RecordWorkspaceGitHubAppInstallation(ctx context.Context, id string, appID, installationID int64, account string) (core.WorkspaceGitHubAppStatus, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordWorkspaceGitHubAppInstallation")
	var result core.WorkspaceGitHubAppStatus
	if installationID <= 0 {
		return result, store.ErrNotFound
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, id).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return store.ErrNotFound
			}
			return err
		}
		var err error
		result, err = scanAppStatus(tx.QueryRow(ctx, `SELECT `+appStatusColumns+` FROM workspace_github_apps WHERE workspace_id=$1`, id))
		if err != nil {
			return err
		}
		if result.AppID != appID {
			return store.ErrGitHubAppChanged
		}
		// The status read hides held values, so the merge reads the raw row. Its
		// row lock makes a message that is being recorded finish first or wait.
		var raw store.GitHubInstallationRecord
		var stored *string
		if err = tx.QueryRow(ctx, `SELECT COALESCE(installation_id,0),COALESCE(pending_installation_id,0),COALESCE(installation_account,''),installation_events FROM workspace_github_apps WHERE workspace_id=$1 FOR UPDATE`, id).Scan(&raw.InstallationID, &raw.PendingID, &raw.Account, &stored); err != nil {
			return err
		}
		if raw.Events, err = store.DecodeGitHubInstallationEvents(stored); err != nil {
			return err
		}
		next := raw.AfterSetup(installationID, account)
		encoded, err := store.EncodeGitHubInstallationEvents(next.Events)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		if _, err = tx.Exec(ctx, `UPDATE workspace_github_apps SET installation_id=$2,installation_account=$3,installation_recorded_at=$4,installation_events=$5,pending_installation_id=NULL WHERE workspace_id=$1`, id, next.InstallationID, next.Account, now, encoded); err != nil {
			return err
		}
		result.InstallationID = next.InstallationID
		result.InstallationAccount = next.Account
		result.InstallationEvents = next.Events
		result.InstallationRecordedAt = &now
		kind := "workspace.github_app_installation_recorded"
		return s.appendAppEvent(ctx, q, kind, result)
	})
	if err != nil {
		return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(err)
	}
	return result, nil
}

// RecordGitHubInstallationFacts checks the App, the connection and the
// installation inside the update itself. The update waits on the App row, so it
// sees the row that a setup or a replacement running at the same time left.
func (s *Store) RecordGitHubInstallationFacts(ctx context.Context, id string, facts core.GitHubInstallationFacts) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordGitHubInstallationFacts")
	if err := store.CheckGitHubInstallationFacts(ctx, id, facts); err != nil {
		return err
	}
	encoded, err := store.EncodeGitHubInstallationEvents(facts.Events)
	if err != nil {
		return err
	}
	_, err = s.boundary.Exec(ctx, `UPDATE workspace_github_apps SET
		installation_account=CASE WHEN installation_id=$4 AND $5::text='' THEN installation_account ELSE $5::text END,
		installation_events=$6::text,
		pending_installation_id=CASE WHEN installation_id=$4 THEN NULL ELSE $4::bigint END
		WHERE workspace_id=$1 AND app_id=$2 AND connected_at=$3
			AND (installation_id=$4 OR ($7::boolean AND installation_id IS NULL))`,
		id, facts.AppID, facts.ConnectedAt, facts.InstallationID, facts.Account, encoded, facts.BeforeSetup)
	return translateBackendConflict(err)
}
func (s *Store) GetWorkspaceGitHubAppStatus(ctx context.Context, id string) (core.WorkspaceGitHubAppStatus, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkspaceGitHubAppStatus")
	result, err := scanAppStatus(s.boundary.QueryRow(ctx, `SELECT `+appStatusColumns+` FROM workspace_github_apps WHERE workspace_id=$1`, id))
	if errors.Is(err, store.ErrNotFound) {
		var exists string
		if e := s.boundary.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1`, id).Scan(&exists); e != nil {
			if errors.Is(e, pgx.ErrNoRows) {
				return core.WorkspaceGitHubAppStatus{}, store.ErrNotFound
			}
			return core.WorkspaceGitHubAppStatus{}, translateBackendConflict(e)
		}
		return core.WorkspaceGitHubAppStatus{}, nil
	}
	return result, translateBackendConflict(err)
}
func (s *Store) GetWorkspaceGitHubAppForUse(ctx context.Context, id string) (core.WorkspaceGitHubAppCredential, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkspaceGitHubAppForUse")
	if err := store.CheckSecretReaderWorkspace(ctx, id, store.ErrNotFound); err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	var r core.WorkspaceGitHubAppCredential
	var at sql.NullTime
	var events *string
	var nonce, ciphertext []byte
	err := s.boundary.QueryRow(ctx, `SELECT `+appStatusColumns+`,private_key_nonce,private_key_ciphertext FROM workspace_github_apps WHERE workspace_id=$1`, id).Scan(&r.WorkspaceID, &r.AppID, &r.AppSlug, &r.ClientID, &r.InstallationID, &r.InstallationAccount, &r.ConnectedBy, &r.ConnectedAt, &at, &events, &nonce, &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, store.ErrNotFound
	}
	if err != nil {
		return r, translateBackendConflict(err)
	}
	a, err := s.gitHubAppKeyAEAD()
	if err != nil {
		return core.WorkspaceGitHubAppCredential{}, translateBackendConflict(err)
	}
	if len(nonce) != a.NonceSize() {
		return core.WorkspaceGitHubAppCredential{}, store.ErrGitHubAppKeyDecrypt
	}
	key, err := a.Open(nil, nonce, ciphertext, []byte("workspace-app:"+id))
	if err != nil {
		return core.WorkspaceGitHubAppCredential{}, store.ErrGitHubAppKeyDecrypt
	}
	r.PrivateKey = string(key)
	// The key is open from here on, so it is registered before any return.
	redact.RegisterSecret(r.PrivateKey, time.Time{})
	if r.InstallationEvents, err = store.DecodeGitHubInstallationEvents(events); err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	r.Connected = true
	if at.Valid {
		r.InstallationRecordedAt = &at.Time
	}
	return r, nil
}
func (s *Store) DeleteWorkspaceGitHubApp(ctx context.Context, id string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "DeleteWorkspaceGitHubApp")
	if id == "" {
		return store.ErrNotFound
	}
	if err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, id).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		// Disconnect must work whatever the row holds, so it does not decode the
		// events.
		result, _, err := scanAppRow(tx.QueryRow(ctx, `SELECT `+appStatusColumns+` FROM workspace_github_apps WHERE workspace_id=$1`, id))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM workspace_github_apps WHERE workspace_id=$1`, id); err != nil {
			return err
		}
		kind := "workspace.github_app_disconnected"
		return s.appendAppEvent(ctx, q, kind, result)
	}); err != nil {
		return err
	}
	redact.BumpGitHubAppKeyGeneration()
	return nil
}

func (s *Store) appendAppEvent(ctx context.Context, q *db.Queries, kind string, status core.WorkspaceGitHubAppStatus) error {
	actor := store.ActorFromContext(ctx)
	_, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{WorkspaceID: status.WorkspaceID, Kind: kind, ActorID: actor.ID, ActorRole: string(actor.Role), PayloadJson: core.JSONPayload(store.WorkspaceGitHubAppEvent(status)), At: timestamp(time.Now().UTC())})
	return err
}
