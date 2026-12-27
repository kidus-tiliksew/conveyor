package singlestore

// DEC-38: this aggregate follows component-identity-membership and component-persistence.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

const (
	signInLinkLifetime       = 30 * time.Minute
	dashboardSessionLifetime = 7 * 24 * time.Hour
)

// signInLinkClaimNone is the holder of an address whose links have all ended.
// A link ID starts with sil_, so no link can have this name.
const signInLinkClaimNone = "none"

// signInLinkClaimKey names the claim that records an address's one live link.
// Link rows and the lock rows are on different partitions, so a transaction
// that gets the lock can still miss a link that its predecessor committed or
// ended. The holder commits on the lock row itself, so the next issuance,
// revocation, or redemption always reads that decision. The holder is the live
// link's ID, signInLinkClaimNone, or empty when no transaction has recorded
// one. Every caller holds the workspace-registry and identity-registry locks
// first.
func signInLinkClaimKey(email string) string { return "signin-link:" + email }

// IssueSignInLink admits any active account or pending invitation. It serves
// only host-local issuance (req-invitations-and-sign-in REQ-3).
func (s *Store) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueSignInLink")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, translateBackendConflict(err)
	}
	host := &hostLinkAudit{}
	return s.issueSignInLink(ctx, email, func(tx *sql.Tx) error {
		// The address is claimed before the read, as a recovery link does, so
		// the read, the rotation and the events belong to one turn on it.
		if _, err := claimKey(ctx, tx, signInLinkClaimKey(email)); err != nil {
			return translateBackendConflict(err)
		}
		// The assignment drops whatever an earlier attempt of the transaction
		// collected.
		var err error
		if host.invitedTo, err = invitedWorkspaces(ctx, tx, email); err != nil {
			return translateBackendConflict(err)
		}
		if len(host.invitedTo) > 0 {
			return nil
		}
		var active bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE email=? AND status='active')", email).Scan(&active); err != nil {
			return translateBackendConflict(err)
		}
		if !active {
			return store.ErrNotFound
		}
		return nil
	}, host, func(tx *sql.Tx) error {
		// The resend names the actor of the call and no user, because nobody
		// signs in to the server host.
		actor := store.ActorFromContext(ctx)
		for _, workspaceID := range host.invitedTo {
			if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationResentAudit); err != nil {
				return err
			}
			if _, err := appendWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), tx, workspaceID, "workspace.invitation_resent", map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": actor.ID}); err != nil {
				return translateBackendConflict(err)
			}
		}
		return nil
	})
}

// hostLinkAudit is what a link issued on the server host records beyond the
// link itself. A nil *hostLinkAudit is any other issuance: the first
// invitation, an operator's resend or a recovery link. A value with no
// workspaces is a host link for an active account that nobody invited, and
// only that one marks its issue event with the host as its source.
type hostLinkAudit struct {
	// invitedTo holds the sorted IDs of the workspaces with a pending
	// invitation for the address. The admission reads it once, and both the
	// source mark and the resend events use that one list.
	invitedTo []string
}

// invitedWorkspaces returns the sorted IDs of the workspaces with a pending
// invitation for email. One link turns every one of them into a role, also one
// to an archived workspace, so the read leaves none out.
func invitedWorkspaces(ctx context.Context, tx *sql.Tx, email string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT workspace_id FROM workspace_membership_invitations WHERE email=? ORDER BY workspace_id", email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var workspaces []string
	for rows.Next() {
		var workspaceID string
		if err := rows.Scan(&workspaceID); err != nil {
			return nil, err
		}
		workspaces = append(workspaces, workspaceID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return workspaces, nil
}

// IssueInvitationSignInLink issues a link only while workspaceID holds a
// pending invitation for email. identityTx's workspace-registry and
// identity-registry lock rows serialize it with revocation and redemption, and
// the resend audit event commits with the link (component-identity-membership).
func (s *Store) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueInvitationSignInLink")
	if !purpose.Valid() {
		return core.IssuedSignInLink{}, errors.New("invalid sign-in link purpose")
	}
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, store.ErrNotFound
	}
	var resentBy string
	if purpose == store.SignInLinkResend {
		credential, ok := store.CredentialFromContext(ctx)
		if !ok || credential.OwnerUserID == "" {
			return core.IssuedSignInLink{}, errors.New("authenticated user credential is required")
		}
		resentBy = credential.OwnerUserID
	}
	return s.issueSignInLink(ctx, email, func(tx *sql.Tx) error {
		var pending bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspace_membership_invitations WHERE workspace_id=? AND email=?)", workspaceID, email).Scan(&pending); err != nil {
			return translateBackendConflict(err)
		}
		if !pending {
			return store.ErrNotFound
		}
		return store.RunIdentityTestHook(ctx, store.IdentityHookInvitationLinkLocked)
	}, nil, func(tx *sql.Tx) error {
		if purpose != store.SignInLinkResend {
			return nil
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationResentAudit); err != nil {
			return err
		}
		actorCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID(resentBy), Role: core.ActorUser})
		_, err := appendWorkspaceEvent(actorCtx, tx, workspaceID, "workspace.invitation_resent", map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": resentBy})
		return translateBackendConflict(err)
	})
}

// IssueMemberRecoveryLink implements store.InvitationSessionStore. The first
// read only finds the member's email, and the locked reads decide. The claims
// come in the order that an account status act takes them: the address, the
// workspace, the account. The workspace claim shows the last role change and
// archive, and the account claim the last status, also when that commit
// released the registry locks before its rows reached this transaction.
func (s *Store) IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueMemberRecoveryLink")
	sentBy, err := store.RecoveryLinkSender(ctx, workspaceID)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	if !store.StorableID(userID) {
		return core.IssuedSignInLink{}, store.ErrNotFound
	}
	var id, email string
	if err := backendRow(ctx, s.db, "SELECT u.id,u.email FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id WHERE b.workspace_id=? AND b.user_id=?", workspaceID, userID).Scan(&id, &email); err != nil {
		return core.IssuedSignInLink{}, identityNotFound(err)
	}
	// The column comparison ignores trailing spaces, and an ID must match
	// exactly.
	if id != userID {
		return core.IssuedSignInLink{}, store.ErrNotFound
	}
	admitted := false
	issued, err := s.issueSignInLink(ctx, email, func(tx *sql.Tx) error {
		if _, err := claimKey(ctx, tx, signInLinkClaimKey(email)); err != nil {
			return translateBackendConflict(err)
		}
		if _, err := claimLiveWorkspace(ctx, tx, workspaceID); err != nil {
			return translateBackendConflict(err)
		}
		if err := awaitAccountStatus(ctx, tx, userID); err != nil {
			return err
		}
		var current, status, role string
		if err := tx.QueryRowContext(ctx, "SELECT email,status FROM users WHERE id=? FOR UPDATE", userID).Scan(&current, &status); err != nil {
			return identityNotFound(err)
		}
		if err := tx.QueryRowContext(ctx, "SELECT role FROM workspace_role_bindings WHERE workspace_id=? AND user_id=? FOR UPDATE", workspaceID, userID).Scan(&role); err != nil {
			return identityNotFound(err)
		}
		if current != email || status != store.AccountActive {
			return store.ErrNotFound
		}
		admitted = true
		return nil
	}, nil, func(tx *sql.Tx) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookRecoveryLinkAudit); err != nil {
			return err
		}
		_, err := appendWorkspaceEvent(ctx, tx, workspaceID, store.EventMemberRecoveryLinkSent, store.MemberRecoveryLinkPayload(workspaceID, userID, sentBy))
		return translateBackendConflict(err)
	})
	if err == nil {
		return issued, nil
	}
	if !admitted && errors.Is(err, store.ErrNotFound) {
		return core.IssuedSignInLink{}, err
	}
	return core.IssuedSignInLink{Email: email}, err
}

// issueSignInLink runs admit under identityTx, rotates earlier unredeemed
// links, stores the new hash, appends identity.signin_link_issued, and then
// runs audit in the same transaction. host is nil for every issuance except the
// one on the server host, whose admit fills it and already holds the claim on
// the address.
func (s *Store) issueSignInLink(ctx context.Context, email string, admit func(*sql.Tx) error, host *hostLinkAudit, audit func(*sql.Tx) error) (core.IssuedSignInLink, error) {
	id, err := randomIdentityID("sil", 12)
	if err != nil {
		return core.IssuedSignInLink{}, translateBackendConflict(err)
	}
	value, err := randomIdentityID("cv_signin_"+id, 32)
	if err != nil {
		return core.IssuedSignInLink{}, translateBackendConflict(err)
	}
	hash := sha256.Sum256([]byte(value))
	expires := time.Now().UTC().Add(signInLinkLifetime).Truncate(time.Microsecond)
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		if err := admit(tx); err != nil {
			return err
		}
		var uid any
		var userID string
		err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE email=? AND status='active'", email).Scan(&userID)
		if err == nil {
			uid = userID
		} else if !errors.Is(err, sql.ErrNoRows) {
			return translateBackendConflict(err)
		}
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM invitation_signin_tokens WHERE token_hash=?", hash[:]).Scan(&n); err != nil {
			return translateBackendConflict(err)
		}
		if n > 0 {
			return errors.New("sign-in hash already exists")
		}
		if host == nil {
			if _, err := claimKey(ctx, tx, signInLinkClaimKey(email)); err != nil {
				return translateBackendConflict(err)
			}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE invitation_signin_tokens SET redeemed_at=CURRENT_TIMESTAMP(6) WHERE email=? AND redeemed_at IS NULL", email); err != nil {
			return translateBackendConflict(err)
		}
		if _, err := writeRow(ctx, tx, rowWrite{table: "invitation_signin_tokens", operation: "INSERT", values: map[string]any{"id": id, "email": email, "user_id": uid, "token_hash": hash[:], "expires_at": expires}}); err != nil {
			return translateBackendConflict(err)
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookSignInLinkStored); err != nil {
			return err
		}
		if err := setClaim(ctx, tx, signInLinkClaimKey(email), id); err != nil {
			return translateBackendConflict(err)
		}
		payload := map[string]any{"signin_link_id": id, "email": email}
		if host != nil && len(host.invitedTo) == 0 {
			payload["source"] = "host"
		}
		if err := appendDeploymentEvent(ctx, tx, "identity.signin_link_issued", payload); err != nil {
			return err
		}
		return audit(tx)
	})
	if err != nil {
		return core.IssuedSignInLink{}, translateBackendConflict(err)
	}
	return core.IssuedSignInLink{Email: email, Value: value, ExpiresAt: expires}, nil
}
func mintDashboardSession(ctx context.Context, tx *sql.Tx, uid string, byLink bool) (core.DashboardSession, error) {
	id, err := randomIdentityID("ses", 12)
	if err != nil {
		return core.DashboardSession{}, translateBackendConflict(err)
	}
	value, err := randomIdentityID("cv_session_"+id, 32)
	if err != nil {
		return core.DashboardSession{}, translateBackendConflict(err)
	}
	hash := sha256.Sum256([]byte(value))
	expires := time.Now().UTC().Add(dashboardSessionLifetime).Truncate(time.Microsecond)
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM dashboard_sessions WHERE session_hash=?", hash[:]).Scan(&n); err != nil {
		return core.DashboardSession{}, translateBackendConflict(err)
	}
	if n > 0 {
		return core.DashboardSession{}, errors.New("session hash already exists")
	}
	if _, err = writeRow(ctx, tx, rowWrite{table: "dashboard_sessions", operation: "INSERT", values: map[string]any{"id": id, "user_id": uid, "session_hash": hash[:], "expires_at": expires, "established_by_link": byLink}}); err != nil {
		return core.DashboardSession{}, translateBackendConflict(err)
	}
	return core.DashboardSession{ID: id, UserID: uid, Value: value, ExpiresAt: expires}, nil
}
func userActorContext(ctx context.Context, uid string) context.Context {
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(uid), Role: core.ActorUser})
}
func (s *Store) RedeemSignInLink(ctx context.Context, candidate string) (core.DashboardSession, core.IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RedeemSignInLink")
	hash := sha256.Sum256([]byte(candidate))
	var session core.DashboardSession
	var user core.IdentityUser
	err := s.identityTx(ctx, func(tx *sql.Tx) error {
		var id, email string
		var uid sql.NullString
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookSignInRedeemLocked); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT id,email,user_id FROM invitation_signin_tokens WHERE token_hash=? AND redeemed_at IS NULL AND expires_at>CURRENT_TIMESTAMP(6)", hash[:]).Scan(&id, &email, &uid); err != nil {
			return unusableLink(identityNotFound(err))
		}
		// The row can still look unused after a revocation, a newer link, or a
		// redemption ended it, so the claim decides when it names something else.
		// An empty holder records no decision, and the row alone decides.
		holder, err := claimKey(ctx, tx, signInLinkClaimKey(email))
		if err != nil {
			return translateBackendConflict(err)
		}
		if holder != "" && holder != id {
			return core.ErrInvalidCredential
		}
		if _, err := tx.ExecContext(ctx, "UPDATE invitation_signin_tokens SET redeemed_at=CURRENT_TIMESTAMP(6) WHERE id=?", id); err != nil {
			return translateBackendConflict(err)
		}
		if err := setClaim(ctx, tx, signInLinkClaimKey(email), signInLinkClaimNone); err != nil {
			return translateBackendConflict(err)
		}
		// Resolving the account also turns its pending invitations into roles. An
		// account that was off at the grant still has invitations, so a link that
		// names an account takes the same step.
		u, err := provisionIdentity(ctx, tx, email, email, true)
		if err != nil {
			return translateBackendConflict(err)
		}
		if !uid.Valid {
			uid = sql.NullString{String: u.ID, Valid: true}
			if _, err = tx.ExecContext(ctx, "UPDATE invitation_signin_tokens SET user_id=? WHERE id=?", u.ID, id); err != nil {
				return translateBackendConflict(err)
			}
		}
		user, err = scanIdentity(tx.QueryRowContext(ctx, "SELECT id,email,display_name,status,created_at FROM users WHERE id=? AND status='active'", uid.String))
		if err != nil {
			return unusableLink(err)
		}
		session, err = mintDashboardSession(ctx, tx, user.ID, true)
		if err != nil {
			return translateBackendConflict(err)
		}
		actorCtx := userActorContext(ctx, user.ID)
		if err = appendDeploymentEvent(actorCtx, tx, "identity.signin_link_redeemed", map[string]any{"signin_link_id": id}); err != nil {
			return translateBackendConflict(err)
		}
		return appendDeploymentEvent(actorCtx, tx, "identity.dashboard_session_created", map[string]any{"session_id": session.ID})
	})
	if err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, translateBackendConflict(err)
	}
	return session, user, nil
}

// unusableLink answers a missing link row or a missing active account as an
// invalid link. Every other error stays a failure of the store, so an outage
// never reads as a refused link.
func unusableLink(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return core.ErrInvalidCredential
	}
	return translateBackendConflict(err)
}
func (s *Store) SignInWithPassword(ctx context.Context, email, password string) (core.DashboardSession, core.IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SignInWithPassword")
	email, normalizeErr := normalizeIdentityEmail(email)
	dummy := fixedDummyPasswordHash()
	encoded := dummy
	var uid string
	if normalizeErr == nil {
		var hash sql.NullString
		err := backendRow(ctx, s.db, "SELECT id,password_hash FROM users WHERE email=? AND status='active'", email).Scan(&uid, &hash)
		if err == nil && hash.Valid {
			encoded = hash.String
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.DashboardSession{}, core.IdentityUser{}, translateBackendConflict(err)
		}
	}
	if !verifyPassword(encoded, password) || encoded == dummy {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	var session core.DashboardSession
	var user core.IdentityUser
	err := s.identityTx(ctx, func(tx *sql.Tx) error {
		var hash sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT id,email,display_name,status,created_at,password_hash FROM users WHERE id=? AND status='active' FOR UPDATE", uid).Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &user.CreatedAt, &hash); err != nil {
			return translateBackendConflict(err)
		}
		if !hash.Valid || subtle.ConstantTimeCompare([]byte(hash.String), []byte(encoded)) != 1 {
			return core.ErrInvalidCredential
		}
		var err error
		session, err = mintDashboardSession(ctx, tx, user.ID, false)
		if err != nil {
			return translateBackendConflict(err)
		}
		return appendDeploymentEvent(userActorContext(ctx, user.ID), tx, "identity.dashboard_session_created", map[string]any{"session_id": session.ID, "method": "password"})
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = core.ErrInvalidCredential
	}
	if err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, translateBackendConflict(err)
	}
	return session, user, nil
}
func (s *Store) SetOwnPassword(ctx context.Context, userID, sessionID, currentPassword, newPassword string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "SetOwnPassword")
	if !validNewPassword(newPassword) {
		return store.ErrInvalidPassword
	}
	encoded, err := hashPassword(newPassword)
	if err != nil {
		return translateBackendConflict(err)
	}
	return s.identityTx(ctx, func(tx *sql.Tx) error {
		var current sql.NullString
		var byLink bool
		err := tx.QueryRowContext(ctx, "SELECT u.password_hash,s.established_by_link FROM users u JOIN dashboard_sessions s ON s.user_id=u.id WHERE u.id=? AND u.status='active' AND s.id=? AND s.revoked_at IS NULL AND s.expires_at>CURRENT_TIMESTAMP(6)", userID, sessionID).Scan(&current, &byLink)
		if errors.Is(err, sql.ErrNoRows) {
			return core.ErrInvalidCredential
		}
		if err != nil {
			return translateBackendConflict(err)
		}
		if current.Valid && !byLink && !verifyPassword(current.String, currentPassword) {
			return store.ErrInvalidCurrentPassword
		}
		if _, err = activityExec(ctx, tx, "", "UPDATE users SET password_hash=? WHERE id=?", encoded, userID); err != nil {
			return translateBackendConflict(err)
		}
		kind := "identity.password_set"
		if current.Valid {
			kind = "identity.password_changed"
		}
		return appendDeploymentEvent(userActorContext(ctx, userID), tx, kind, map[string]any{"session_id": sessionID})
	})
}
func (s *Store) SetOwnDisplayName(ctx context.Context, userID, sessionID, name string) (core.CallerIdentity, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetOwnDisplayName")
	var r core.CallerIdentity
	err := s.identityTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, "SELECT u.id,u.email,u.display_name FROM users u JOIN dashboard_sessions s ON s.user_id=u.id WHERE u.id=? AND u.status='active' AND s.id=? AND s.revoked_at IS NULL AND s.expires_at>CURRENT_TIMESTAMP(6)", userID, sessionID).Scan(&r.ID, &r.Email, &r.DisplayName)
		if errors.Is(err, sql.ErrNoRows) {
			return core.ErrInvalidCredential
		}
		if err != nil {
			return translateBackendConflict(err)
		}
		if _, err = activityExec(ctx, tx, "", "UPDATE users SET display_name=? WHERE id=?", name, userID); err != nil {
			return translateBackendConflict(err)
		}
		r.DisplayName = name
		return appendDeploymentEvent(ctx, tx, "identity.display_name_changed", map[string]any{"user_id": userID, "session_id": sessionID})
	})
	return r, translateBackendConflict(err)
}

// dashboardSessionRefreshInterval bounds how often verification writes a
// session. A session used within it is verified by a read alone, so the
// seven-day sliding expiry keeps at most this much slack
// (component-identity-membership).
const dashboardSessionRefreshInterval = 5 * time.Minute

// dashboardSessionRead is one verification read of a live session.
type dashboardSessionRead struct {
	id, userID               string
	establishedByLink, stale bool
	now                      time.Time
}

// readDashboardSession reads a live session by its hash on the ordinary
// handle, outside identityTx and its registry locks: unrevoked, unexpired by
// the database clock, and owned by an active user. It returns the database
// time and whether the last use, or creation for an unused session, is older
// than the refresh interval.
func (s *Store) readDashboardSession(ctx context.Context, hash []byte) (dashboardSessionRead, error) {
	var r dashboardSessionRead
	err := backendRow(ctx, s.db, "SELECT s.id,s.user_id,s.established_by_link,COALESCE(s.last_used_at,s.created_at)<DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL ? MICROSECOND),CURRENT_TIMESTAMP(6) FROM dashboard_sessions s JOIN users u ON u.id=s.user_id WHERE s.session_hash=? AND s.revoked_at IS NULL AND s.expires_at>CURRENT_TIMESTAMP(6) AND u.status='active'",
		dashboardSessionRefreshInterval.Microseconds(), hash).Scan(&r.id, &r.userID, &r.establishedByLink, &r.stale, &r.now)
	if errors.Is(err, sql.ErrNoRows) {
		return dashboardSessionRead{}, core.ErrInvalidCredential
	}
	if err != nil {
		return dashboardSessionRead{}, translateBackendConflict(err)
	}
	return r, nil
}

// VerifyDashboardSession reads before it writes and never enters identityTx.
// A stale session gets one conditional UPDATE that repeats every validity
// predicate; the call that changes the row returns the expiry it wrote, and a
// call that changes nothing rereads the session and succeeds without refresh
// output or fails as invalid (component-identity-membership).
func (s *Store) VerifyDashboardSession(ctx context.Context, candidate string) (core.AuthenticatedCredential, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "VerifyDashboardSession")
	hash := sha256.Sum256([]byte(candidate))
	session, err := s.readDashboardSession(ctx, hash[:])
	if err != nil {
		return core.AuthenticatedCredential{}, err
	}
	if err = store.RunIdentityTestHook(ctx, store.IdentityHookSessionRead); err != nil {
		return core.AuthenticatedCredential{}, err
	}
	var refreshed time.Time
	if session.stale {
		if err = store.RunIdentityTestHook(ctx, store.IdentityHookSessionRefreshing); err != nil {
			return core.AuthenticatedCredential{}, err
		}
		expires := session.now.Add(dashboardSessionLifetime)
		result, err := backendExec(ctx, s.db, "UPDATE dashboard_sessions SET last_used_at=?,expires_at=? WHERE id=? AND revoked_at IS NULL AND expires_at>CURRENT_TIMESTAMP(6) AND COALESCE(last_used_at,created_at)<DATE_SUB(CURRENT_TIMESTAMP(6),INTERVAL ? MICROSECOND) AND user_id IN (SELECT id FROM users WHERE status='active')",
			session.now, expires, session.id, dashboardSessionRefreshInterval.Microseconds())
		if err != nil {
			return core.AuthenticatedCredential{}, translateBackendConflict(err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return core.AuthenticatedCredential{}, translateBackendConflict(err)
		}
		if changed == 1 {
			if err = store.RunIdentityTestHook(ctx, store.IdentityHookSessionRefreshed); err != nil {
				return core.AuthenticatedCredential{}, err
			}
			refreshed = expires
		} else if session, err = s.readDashboardSession(ctx, hash[:]); err != nil {
			// A concurrent verification refreshed first, or the session lost
			// its validity in between; the reread decides which.
			return core.AuthenticatedCredential{}, err
		}
	}
	var operator bool
	if err = backendRow(ctx, s.db, "SELECT EXISTS(SELECT 1 FROM workspace_role_bindings b"+liveWorkspaceJoin+"WHERE b.user_id=? AND b.role='operator')", session.userID).Scan(&operator); err != nil {
		return core.AuthenticatedCredential{}, translateBackendConflict(err)
	}
	scope := core.CredentialScopeUser
	if operator {
		scope = core.CredentialScopeOperator
	}
	return core.AuthenticatedCredential{ID: session.id, OwnerUserID: session.userID, Kind: core.CredentialUser, Scope: scope, Method: core.CredentialMethodSession, SessionExpiresAt: refreshed, SessionEstablishedByLink: session.establishedByLink}, nil
}
func (s *Store) RevokeDashboardSession(ctx context.Context, uid, id string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeDashboardSession")
	return s.identityTx(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, "UPDATE dashboard_sessions SET revoked_at=CURRENT_TIMESTAMP(6) WHERE id=? AND user_id=? AND revoked_at IS NULL", id, uid)
		if err != nil {
			return translateBackendConflict(err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return translateBackendConflict(err)
		}
		if n != 1 {
			return store.ErrNotFound
		}
		return appendDeploymentEvent(userActorContext(ctx, uid), tx, "identity.dashboard_session_revoked", map[string]any{"session_id": id})
	})
}
func (s *Store) RecordInvitationDelivery(ctx context.Context, email, outcome string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordInvitationDelivery")
	if outcome != "sent" && outcome != "failed" && outcome != "fallback" {
		return errors.New("invalid invitation delivery outcome")
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		return appendDeploymentEvent(ctx, tx, "identity.invitation_delivery_"+outcome, map[string]any{"email": email})
	})
}
