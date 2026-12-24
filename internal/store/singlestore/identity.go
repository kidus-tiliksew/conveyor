package singlestore

// DEC-38: this aggregate follows component-identity-membership and component-persistence.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Identity writes share a deployment lock because email and hash uniqueness
// span shards. Workspace bootstrap takes workspace-registry first too.
func (s *Store) identityTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockKey(ctx, tx, "workspace-registry"); err != nil {
			return translateBackendConflict(err)
		}
		if err := lockKey(ctx, tx, "identity-registry"); err != nil {
			return translateBackendConflict(err)
		}
		return fn(tx)
	})
}
func normalizeIdentityEmail(value string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(value))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || !strings.Contains(email, "@") {
		return "", errors.New("email must be a valid normalized address")
	}
	return email, nil
}
func randomIdentityID(prefix string, size int) (string, error) {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return "", translateBackendConflict(err)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(b), nil
}
func checkSingletonOrganization(ids []string) error {
	if len(ids) > 1 || len(ids) == 1 && ids[0] != "deployment" {
		return errors.New("deployment must contain exactly one organization with id deployment")
	}
	return nil
}
func ensureOrganization(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM orgs ORDER BY id")
	if err != nil {
		return false, translateBackendConflict(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return false, translateBackendConflict(err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, translateBackendConflict(err)
	}
	if err = checkSingletonOrganization(ids); err != nil {
		return false, translateBackendConflict(err)
	}
	if len(ids) == 0 {
		_, err = writeRow(ctx, tx, rowWrite{table: "orgs", operation: "INSERT", values: map[string]any{"id": "deployment", "name": name, "singleton": true}})
		return err == nil, translateBackendConflict(err)
	}
	result, err := tx.ExecContext(ctx, "UPDATE orgs SET singleton=TRUE WHERE id='deployment' AND singleton=FALSE")
	if err != nil {
		return false, translateBackendConflict(err)
	}
	n, err := result.RowsAffected()
	return n > 0, translateBackendConflict(err)
}
func scanIdentity(row interface{ Scan(...any) error }) (core.IdentityUser, error) {
	var u core.IdentityUser
	err := row.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Status, &u.CreatedAt)
	return u, identityNotFound(err)
}

// provisionIdentity resolves or creates the account and consumes its pending
// invitations. byLink selects sign-in link redemption, whose grants are
// attributed to the redeemed account rather than to the inviter
// (req-accounts-and-membership AC-3.1).
func provisionIdentity(ctx context.Context, tx *sql.Tx, email, name string, byLink bool) (core.IdentityUser, error) {
	u, err := scanIdentity(tx.QueryRowContext(ctx, "SELECT id,email,display_name,status,created_at FROM users WHERE email=?", email))
	if errors.Is(err, store.ErrNotFound) {
		id, e := randomIdentityID("usr", 12)
		if e != nil {
			return u, translateBackendConflict(e)
		}
		u = core.IdentityUser{ID: id, Email: email, DisplayName: name, Status: "active", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		_, err = writeRow(ctx, tx, rowWrite{table: "users", operation: "INSERT", values: map[string]any{"id": u.ID, "email": email, "display_name": name, "status": "active", "created_at": u.CreatedAt}})
	}
	if err != nil {
		return u, translateBackendConflict(err)
	}
	if u.Status != "active" {
		if byLink {
			// A link to a deactivated account is refused like an unknown link.
			return u, core.ErrInvalidCredential
		}
		return u, errors.New("provisioned account is deactivated")
	}
	rows, err := tx.QueryContext(ctx, "SELECT workspace_id,role,invited_by FROM workspace_membership_invitations WHERE email=? ORDER BY workspace_id", email)
	if err != nil {
		return u, translateBackendConflict(err)
	}
	type invitation struct{ ws, role, by string }
	var items []invitation
	for rows.Next() {
		var i invitation
		if err = rows.Scan(&i.ws, &i.role, &i.by); err != nil {
			rows.Close()
			return u, translateBackendConflict(err)
		}
		items = append(items, i)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return u, translateBackendConflict(err)
	}
	for _, i := range items {
		// A sign-in turns every pending invitation into a role, also one to an
		// archived workspace, where the role grants nothing until the restore.
		claim, err := claimWorkspaceAccess(ctx, tx, i.ws)
		if err != nil {
			return u, translateBackendConflict(err)
		}
		if err = identityWorkspace(ctx, tx, i.ws); err != nil {
			return u, translateBackendConflict(err)
		}
		if _, err = activityExec(ctx, tx, i.ws, "INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES(?,?,?) ON DUPLICATE KEY UPDATE role=VALUES(role),updated_at=CURRENT_TIMESTAMP(6)", i.ws, u.ID, i.role); err != nil {
			return u, translateBackendConflict(err)
		}
		if err = claim.recordRole(ctx, tx, u.ID, core.WorkspaceRole(i.role)); err != nil {
			return u, translateBackendConflict(err)
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM workspace_membership_invitations WHERE workspace_id=? AND email=?", i.ws, email); err != nil {
			return u, translateBackendConflict(err)
		}
		actorID := store.UserActorID(i.by)
		payload := map[string]any{"workspace_id": i.ws, "user_id": u.ID, "email": u.Email, "role": i.role, "invitation": false, "redemption": true, "granted_by": i.by}
		if byLink {
			actorID = store.UserActorID(u.ID)
			payload["invited_by"] = i.by
		}
		actorCtx := store.WithActor(ctx, store.Actor{ID: actorID, Role: core.ActorUser})
		if _, err = appendWorkspaceEvent(actorCtx, tx, i.ws, "workspace.membership_granted", payload); err != nil {
			return u, translateBackendConflict(err)
		}
	}
	return u, nil
}
func identityWorkspace(ctx context.Context, tx *sql.Tx, ws string) error {
	var org string
	err := tx.QueryRowContext(ctx, "SELECT org_id FROM workspaces WHERE id=? FOR UPDATE", ws).Scan(&org)
	if err != nil {
		return identityNotFound(err)
	}
	if org != "deployment" {
		return errors.New("workspace organization differs from deployment")
	}
	return nil
}
func (s *Store) ProvisionIdentityUser(ctx context.Context, email, name string) (core.IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProvisionIdentityUser")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IdentityUser{}, translateBackendConflict(err)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return core.IdentityUser{}, errors.New("display name is required")
	}
	var u core.IdentityUser
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		if _, err := ensureOrganization(ctx, tx, "Conveyor"); err != nil {
			return translateBackendConflict(err)
		}
		var err error
		u, err = provisionIdentity(ctx, tx, email, name, false)
		return translateBackendConflict(err)
	})
	return u, translateBackendConflict(err)
}

// BootstrapIdentity maps the configured deployment token to the
// instance-administration principal, the owner of the sole
// deployment_credential marker. A live marker keeps its owner across restart,
// configuration change, and rotation; without a marker the configured first
// operator becomes the owner. It never writes a workspace binding, so
// demotions and exclusions survive every restart (DEC-75(3), DEC-75(4)).
func (s *Store) BootstrapIdentity(ctx context.Context, identity config.FirstOperatorIdentity, legacyToken string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BootstrapIdentity")
	email, err := normalizeIdentityEmail(identity.Email)
	if err != nil {
		return false, translateBackendConflict(err)
	}
	name, org := strings.TrimSpace(identity.DisplayName), strings.TrimSpace(identity.OrganizationName)
	if name == "" || org == "" {
		return false, errors.New("organization name and first operator display name are required")
	}
	if legacyToken == "" {
		return false, errors.New("legacy API token is required for identity bootstrap")
	}
	hash := sha256.Sum256([]byte(legacyToken))
	changed := false
	// Startup bootstrap binds the explicit system actor for its deployment
	// audit rows (component-persistence, Actor context).
	systemCtx := store.WithActor(ctx, store.SystemActor("system"))
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapLocked); err != nil {
			return err
		}
		orgCreated, err := ensureOrganization(ctx, tx, org)
		if err != nil {
			return translateBackendConflict(err)
		}
		changed = orgCreated
		var id, userID, status, kind, scope string
		var oldHash []byte
		var revoked sql.NullTime
		legacyErr := tx.QueryRowContext(ctx, "SELECT t.id,t.user_id,t.token_hash,t.kind,t.scope,t.revoked_at,u.status FROM user_tokens t JOIN users u ON u.id=t.user_id WHERE t.deployment_credential=TRUE").Scan(&id, &userID, &oldHash, &kind, &scope, &revoked, &status)
		if legacyErr != nil && !errors.Is(legacyErr, sql.ErrNoRows) {
			return legacyErr
		}
		marked := legacyErr == nil
		same := marked && subtle.ConstantTimeCompare(oldHash, hash[:]) == 1
		if same && revoked.Valid {
			return errors.New("legacy token revoked; remove CONVEYOR_API_TOKEN or issue a new PAT")
		}
		if marked && status != "active" {
			// An inactive owner fails closed; no other operator replaces it.
			return errors.New("deployment owner account is deactivated; reactivate it before startup")
		}
		if marked && !revoked.Valid {
			if same && kind == "user" && scope == "operator" {
				return store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapBeforeCommit)
			}
			if err := checkTokenHash(ctx, tx, hash[:], id); err != nil {
				return translateBackendConflict(err)
			}
			values := map[string]any{"token_hash": hash[:], "kind": "user", "scope": "operator", "deployment_credential": true}
			if !same {
				values["last_used_at"] = nil
			}
			if _, err := writeRow(ctx, tx, rowWrite{table: "user_tokens", operation: "UPDATE", values: values, where: map[string]any{"id": id}}); err != nil {
				return translateBackendConflict(err)
			}
			changed = true
			if err := appendDeploymentEvent(systemCtx, tx, "identity.legacy_token_rotated", map[string]any{"credential_id": id}); err != nil {
				return translateBackendConflict(err)
			}
			return store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapBeforeCommit)
		}
		ownerID := userID
		if marked {
			// A revoked marker keeps its owner; the new deployment token is
			// reissued to the same account (DEC-75(3)).
			if _, err = writeRow(ctx, tx, rowWrite{table: "user_tokens", operation: "UPDATE", values: map[string]any{"label": "retired legacy API token", "deployment_credential": false}, where: map[string]any{"id": id}}); err != nil {
				return translateBackendConflict(err)
			}
		} else {
			u, err := provisionIdentity(ctx, tx, email, name, false)
			if err != nil {
				if err.Error() == "provisioned account is deactivated" {
					return errors.New("configured first operator account is deactivated")
				}
				return translateBackendConflict(err)
			}
			ownerID = u.ID
			if _, err = tx.ExecContext(ctx, "UPDATE orgs SET name=? WHERE id='deployment' AND name='Conveyor'", org); err != nil {
				return translateBackendConflict(err)
			}
		}
		tokenID, err := randomIdentityID("pat", 12)
		if err != nil {
			return translateBackendConflict(err)
		}
		if err = checkTokenHash(ctx, tx, hash[:], ""); err != nil {
			return translateBackendConflict(err)
		}
		if _, err = writeRow(ctx, tx, rowWrite{table: "user_tokens", operation: "INSERT", values: map[string]any{"id": tokenID, "user_id": ownerID, "label": "legacy API token", "token_hash": hash[:], "kind": "user", "scope": "operator", "deployment_credential": true}}); err != nil {
			return translateBackendConflict(err)
		}
		if marked {
			if err = appendDeploymentEvent(systemCtx, tx, "identity.legacy_token_rotated", map[string]any{"credential_id": tokenID}); err != nil {
				return translateBackendConflict(err)
			}
		}
		changed = true
		return store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapBeforeCommit)
	})
	return changed && err == nil, translateBackendConflict(err)
}

// deploymentOwner returns the active owner of the deployment marker inside a
// transaction that already holds the registry locks.
func deploymentOwner(ctx context.Context, tx *sql.Tx) (string, bool, error) {
	var owner string
	err := tx.QueryRowContext(ctx, "SELECT u.id FROM user_tokens t JOIN users u ON u.id=t.user_id WHERE t.deployment_credential=TRUE AND u.status='active'").Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, translateBackendConflict(err)
	}
	return owner, true, nil
}

// DeactivateAccount implements store.IdentityProvisioner.
func (s *Store) DeactivateAccount(ctx context.Context, email string) (store.AccountStatusResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DeactivateAccount")
	return s.setAccountStatus(ctx, email, store.AccountDeactivated)
}

// ReactivateAccount implements store.IdentityProvisioner.
func (s *Store) ReactivateAccount(ctx context.Context, email string) (store.AccountStatusResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReactivateAccount")
	return s.setAccountStatus(ctx, email, store.AccountActive)
}

func (s *Store) setAccountStatus(ctx context.Context, email, status string) (store.AccountStatusResult, error) {
	callerID, err := store.AccountStatusCaller(ctx, status)
	if err != nil {
		return store.AccountStatusResult{}, err
	}
	if email, err = normalizeIdentityEmail(email); err != nil {
		return store.AccountStatusResult{}, err
	}
	var result store.AccountStatusResult
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		// The email's lock row orders this act with a link's issue, use and
		// end. It names the link and not the account, so this act never
		// changes its holder.
		if _, err := claimKey(ctx, tx, signInLinkClaimKey(email)); err != nil {
			return translateBackendConflict(err)
		}
		ownerID, err := claimedDeploymentOwner(ctx, tx)
		if err != nil {
			return err
		}
		var userID string
		err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE email=?", email).Scan(&userID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return translateBackendConflict(err)
		}
		// An earlier act can release the registry locks before its status
		// reaches this transaction, so every status that this act decides from
		// waits for the value that its own claim names.
		accounts := []string{ownerID, userID}
		if status == store.AccountDeactivated {
			// The access claim of a workspace shows whether its last role change,
			// archive or restore has reached this transaction.
			operated, err := identityColumn(ctx, tx, "SELECT workspace_id FROM workspace_role_bindings WHERE user_id=? AND role='operator' ORDER BY workspace_id", userID)
			if err != nil {
				return err
			}
			for _, id := range operated {
				_, err := claimWorkspaceAccess(ctx, tx, id)
				if errors.Is(err, store.ErrRetryable) {
					// The claim's own error names the workspace, and the
					// administrator may have no role there.
					return fmt.Errorf("%w: the last access change of an operated workspace is not visible", store.ErrRetryable)
				}
				if err != nil {
					return translateBackendConflict(err)
				}
			}
			operators, err := operatorsBeside(ctx, tx, userID)
			if err != nil {
				return err
			}
			accounts = append(accounts, operators...)
		}
		slices.Sort(accounts)
		for _, id := range slices.Compact(accounts) {
			if id == "" {
				continue
			}
			if err := awaitAccountStatus(ctx, tx, id); err != nil {
				return err
			}
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookAccountStatusLocked); err != nil {
			return err
		}
		ownerStatus, err := accountStatus(ctx, tx, ownerID)
		if err != nil {
			return err
		}
		ownerActive := ownerStatus == store.AccountActive
		if callerID != "" && (!ownerActive || ownerID != callerID) {
			return store.ErrInstanceAdministrationRequired
		}
		var current string
		if err := tx.QueryRowContext(ctx, "SELECT status FROM users WHERE id=? AND email=? FOR UPDATE", userID, email).Scan(&current); err != nil {
			return identityNotFound(err)
		}
		if status == store.AccountDeactivated && ownerActive && ownerID == userID {
			return store.ErrInstanceAdministratorProtected
		}
		if current != status {
			if _, err := activityExec(ctx, tx, "", "UPDATE users SET status=? WHERE id=?", status, userID); err != nil {
				return translateBackendConflict(err)
			}
			if err := setClaim(ctx, tx, accountStatusClaimKey(userID), status); err != nil {
				return translateBackendConflict(err)
			}
		}
		var vacancies []store.AccountVacancy
		if status == store.AccountDeactivated {
			if vacancies, err = accountVacancies(ctx, tx, userID, callerID); err != nil {
				return err
			}
		}
		if current != status {
			if err := store.RunIdentityTestHook(ctx, store.IdentityHookAccountStatusAudit); err != nil {
				return err
			}
			kind, payload := store.AccountStatusEvent(status, userID, email)
			if err := appendDeploymentEvent(ctx, tx, kind, payload); err != nil {
				return err
			}
		}
		result = store.NewAccountStatusResult(status, vacancies)
		return nil
	})
	if err != nil {
		return store.AccountStatusResult{}, translateBackendConflict(err)
	}
	return result, nil
}

// accountStatusClaimKey names the claim whose holder is the status that the
// last status act gave an account. It is empty until the first act.
func accountStatusClaimKey(userID string) string { return "account-status:" + userID }

// awaitAccountStatus locks an account's status claim and waits until this
// transaction reads the status that the claim names.
func awaitAccountStatus(ctx context.Context, tx *sql.Tx, userID string) error {
	holder, err := claimKey(ctx, tx, accountStatusClaimKey(userID))
	if err != nil {
		return translateBackendConflict(err)
	}
	if holder == "" {
		return nil
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		status, err := accountStatus(ctx, tx, userID)
		return status == holder, err
	})
	if err != nil {
		return translateBackendConflict(err)
	}
	if !visible {
		return fmt.Errorf("%w: the claimed account status is not visible", store.ErrRetryable)
	}
	return nil
}

// accountStatus reads one account's status, empty when no account has the ID.
func accountStatus(ctx context.Context, tx *sql.Tx, userID string) (string, error) {
	var status string
	err := tx.QueryRowContext(ctx, "SELECT status FROM users WHERE id=?", userID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return status, translateBackendConflict(err)
}

// claimedDeploymentOwner returns the user that owns the deployment marker,
// active or not, and an empty ID when there is no marker. The marker's claim
// names its row, and the row can still be on its way to this transaction. A
// marker written before claims existed has no holder, and its row decides.
func claimedDeploymentOwner(ctx context.Context, tx *sql.Tx) (string, error) {
	holder, err := claimKey(ctx, tx, "one-deployment-credential")
	if err != nil {
		return "", translateBackendConflict(err)
	}
	var ownerID string
	if holder == "" {
		err := tx.QueryRowContext(ctx, "SELECT user_id FROM user_tokens WHERE deployment_credential=TRUE").Scan(&ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return ownerID, translateBackendConflict(err)
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		err := tx.QueryRowContext(ctx, "SELECT user_id FROM user_tokens WHERE id=? AND deployment_credential=TRUE", holder).Scan(&ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		return "", translateBackendConflict(err)
	}
	if !visible {
		return "", fmt.Errorf("%w: the claimed deployment credential is not visible", store.ErrRetryable)
	}
	return ownerID, nil
}

// operatorsBeside returns every other operator of the workspaces that userID
// operates.
func operatorsBeside(ctx context.Context, tx *sql.Tx, userID string) ([]string, error) {
	return identityColumn(ctx, tx, `SELECT DISTINCT o.user_id
		FROM workspace_role_bindings b JOIN workspace_role_bindings o ON o.workspace_id=b.workspace_id
		WHERE b.user_id=? AND b.role='operator' AND o.role='operator' AND o.user_id<>?`, userID, userID)
}

// identityColumn reads the one text column that query selects.
func identityColumn(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, translateBackendConflict(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return values, nil
}

// accountVacancies returns each live workspace that targetID operates and that
// has no other active operator. The target itself is deactivated here. Nobody
// can work in an archived workspace, so it is neither named nor counted.
func accountVacancies(ctx context.Context, tx *sql.Tx, targetID, callerID string) ([]store.AccountVacancy, error) {
	staffed, err := identityColumn(ctx, tx, `SELECT DISTINCT o.workspace_id
		FROM workspace_role_bindings b JOIN workspace_role_bindings o ON o.workspace_id=b.workspace_id
		JOIN users u ON u.id=o.user_id
		WHERE b.user_id=? AND b.role='operator' AND o.role='operator' AND o.user_id<>? AND u.status='active'`, targetID, targetID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT b.workspace_id,c.user_id IS NOT NULL
		FROM workspace_role_bindings b`+liveWorkspaceJoin+`
		LEFT JOIN workspace_role_bindings c ON c.workspace_id=b.workspace_id AND c.user_id=?
		WHERE b.user_id=? AND b.role='operator'`, callerID, targetID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var vacancies []store.AccountVacancy
	for rows.Next() {
		var vacancy store.AccountVacancy
		if err := rows.Scan(&vacancy.WorkspaceID, &vacancy.Visible); err != nil {
			return nil, translateBackendConflict(err)
		}
		if !slices.Contains(staffed, vacancy.WorkspaceID) {
			vacancies = append(vacancies, vacancy)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return vacancies, nil
}

func (s *Store) GetCallerIdentity(ctx context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCallerIdentity")
	var r core.CallerIdentity
	var err error
	if workspaceID == "" {
		err = backendRow(ctx, s.db, "SELECT id,email,display_name FROM users WHERE id=? AND status='active'", userID).Scan(&r.ID, &r.Email, &r.DisplayName)
	} else {
		err = backendRow(ctx, s.db, "SELECT u.id,u.email,u.display_name,b.role FROM users u JOIN workspace_role_bindings b ON b.user_id=u.id"+liveWorkspaceJoin+"WHERE u.id=? AND u.status='active' AND b.workspace_id=?", userID, workspaceID).Scan(&r.ID, &r.Email, &r.DisplayName, &r.Role)
	}
	return r, identityNotFound(err)
}
func checkTokenHash(ctx context.Context, tx *sql.Tx, hash []byte, id string) error {
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_tokens WHERE token_hash=? AND id<>?", hash, id).Scan(&n); err != nil {
		return translateBackendConflict(err)
	}
	if n > 0 {
		return fmt.Errorf("credential hash already exists")
	}
	return nil
}
