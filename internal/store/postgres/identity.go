package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var ErrInvalidPersonalAccessToken = core.ErrInvalidCredential

type IdentityUser = core.IdentityUser

// The credential shapes are core types so the self-service store boundary in
// internal/store can name them without importing this package.
type PersonalAccessToken = core.PersonalAccessToken

type IssuedPersonalAccessToken = core.IssuedPersonalAccessToken

// GetCallerIdentity resolves only the credential-derived user. A workspace
// role is joined only when the HTTP boundary has supplied an authorized
// workspace context; the join also closes membership-revocation races.
func (s *Store) GetCallerIdentity(ctx context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCallerIdentity")
	var identity core.CallerIdentity
	if workspaceID == "" {
		err := s.boundary.QueryRow(ctx, `SELECT id,email,display_name FROM users WHERE id=$1 AND status='active'`, userID).
			Scan(&identity.ID, &identity.Email, &identity.DisplayName)
		if errors.Is(err, pgx.ErrNoRows) {
			return core.CallerIdentity{}, store.ErrNotFound
		}
		return identity, err
	}
	err := s.boundary.QueryRow(ctx, `SELECT u.id,u.email,u.display_name,b.role
		FROM users u JOIN workspace_role_bindings b ON b.user_id=u.id`+liveWorkspaceJoin+`
		WHERE u.id=$1 AND u.status='active' AND b.workspace_id=$2`, userID, workspaceID).
		Scan(&identity.ID, &identity.Email, &identity.DisplayName, &identity.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.CallerIdentity{}, store.ErrNotFound
	}
	return identity, err
}

// SetOwnDisplayName updates only the active user joined to the verified live
// dashboard session and records the credential-derived self-service act in the
// same transaction (REQ-10/AC-10.8).
func (s *Store) SetOwnDisplayName(ctx context.Context, userID, sessionID, displayName string) (core.CallerIdentity, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetOwnDisplayName")
	var identity core.CallerIdentity
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := tx.QueryRow(ctx, `UPDATE users u SET display_name=$3
			FROM dashboard_sessions s
			WHERE u.id=$1 AND u.status='active' AND s.id=$2 AND s.user_id=u.id
				AND s.revoked_at IS NULL AND s.expires_at>now()
			RETURNING u.id,u.email,u.display_name`, userID, sessionID, displayName).
			Scan(&identity.ID, &identity.Email, &identity.DisplayName); err != nil {
			return notFound(err, "dashboard session")
		}
		actor := store.ActorFromContext(ctx)
		return insertDeploymentEvent(ctx, q, db.InsertDeploymentEventParams{
			Kind: "identity.display_name_changed", ActorID: actor.ID, ActorRole: string(actor.Role),
			PayloadJson: core.JSONPayload(map[string]any{"user_id": userID, "session_id": sessionID}),
			At:          pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		})
	})
	if errors.Is(err, store.ErrNotFound) {
		return core.CallerIdentity{}, core.ErrInvalidCredential
	}
	return identity, err
}

// BootstrapIdentity maps the configured deployment token to the
// instance-administration principal, the owner of the sole
// deployment_credential marker. The advisory lock makes rotation idempotent
// and serializes first-workspace seeding. A live marker keeps its owner
// across restart, configuration change, and rotation; without a marker the
// configured first operator becomes the owner. Bootstrap never writes a
// workspace binding, so demotions and exclusions survive every restart
// (DEC-75(3), DEC-75(4)).
func (s *Store) BootstrapIdentity(ctx context.Context, identity config.FirstOperatorIdentity, legacyToken string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BootstrapIdentity")
	identity.Email = strings.ToLower(strings.TrimSpace(identity.Email))
	identity.DisplayName = strings.TrimSpace(identity.DisplayName)
	identity.OrganizationName = strings.TrimSpace(identity.OrganizationName)
	address, err := mail.ParseAddress(identity.Email)
	if err != nil || address.Address != identity.Email || !strings.Contains(identity.Email, "@") {
		return false, errors.New("first operator email must be a valid email address")
	}
	if identity.DisplayName == "" || identity.OrganizationName == "" {
		return false, errors.New("organization name and first operator display name are required")
	}
	if legacyToken == "" {
		return false, errors.New("legacy API token is required for identity bootstrap")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-bootstrap'))"); err != nil {
		return false, fmt.Errorf("lock identity bootstrap: %w", err)
	}
	if err := store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapLocked); err != nil {
		return false, err
	}
	q := s.queries.WithTx(tx)
	hash := sha256.Sum256([]byte(legacyToken))
	var legacy struct {
		id, userID, status, kind, scope string
		tokenHash                       []byte
		revoked                         pgtype.Timestamptz
	}
	legacyErr := tx.QueryRow(ctx, `SELECT t.id,t.user_id,t.token_hash,t.kind,t.scope,t.revoked_at,u.status
		FROM user_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.deployment_credential FOR UPDATE OF t`).Scan(
		&legacy.id, &legacy.userID, &legacy.tokenHash, &legacy.kind, &legacy.scope, &legacy.revoked, &legacy.status,
	)
	if legacyErr != nil && !errors.Is(legacyErr, pgx.ErrNoRows) {
		return false, fmt.Errorf("read legacy API token mapping: %w", legacyErr)
	}
	marked := legacyErr == nil
	sameHash := marked && subtle.ConstantTimeCompare(legacy.tokenHash, hash[:]) == 1
	if marked && legacy.revoked.Valid && sameHash {
		return false, errors.New("legacy token revoked; remove CONVEYOR_API_TOKEN or issue a new PAT")
	}
	if marked && legacy.status != "active" {
		// An inactive owner fails closed; no other operator replaces it.
		return false, errors.New("deployment owner account is deactivated; reactivate it before startup")
	}
	commit := func() (bool, error) {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapBeforeCommit); err != nil {
			return false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit identity bootstrap: %w", err)
		}
		return true, nil
	}
	if marked && !legacy.revoked.Valid {
		if sameHash && legacy.kind == string(core.CredentialUser) && legacy.scope == string(core.CredentialScopeOperator) {
			if err := store.RunIdentityTestHook(ctx, store.IdentityHookBootstrapBeforeCommit); err != nil {
				return false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return false, err
			}
			return false, nil
		}
		if sameHash {
			if _, err := tx.Exec(ctx, `UPDATE user_tokens
				SET kind='user',scope='operator'
				WHERE id=$1`, legacy.id); err != nil {
				return false, fmt.Errorf("repair legacy API token mapping: %w", err)
			}
		} else if _, err := tx.Exec(ctx, `UPDATE user_tokens
			SET token_hash=$1,kind='user',scope='operator',last_used_at=NULL
			WHERE id=$2 AND revoked_at IS NULL`, hash[:], legacy.id); err != nil {
			return false, fmt.Errorf("rotate legacy API token mapping: %w", err)
		}
		if err := auditLegacyTokenLifecycle(ctx, q, legacy.id, "identity.legacy_token_rotated"); err != nil {
			return false, err
		}
		return commit()
	}

	ownerID := legacy.userID
	if marked {
		// A revoked marker keeps its owner; the new deployment token is
		// reissued to the same account (DEC-75(3)).
		if _, err := tx.Exec(ctx, `UPDATE user_tokens
			SET label='retired legacy API token',deployment_credential=false
			WHERE id=$1`, legacy.id); err != nil {
			return false, fmt.Errorf("retire revoked legacy API token mapping: %w", err)
		}
	} else {
		row, err := provisionIdentityUserInTx(ctx, tx, q, identity.Email, identity.DisplayName, false)
		if err != nil {
			if err.Error() == "provisioned account is deactivated" {
				return false, errors.New("configured first operator account is deactivated")
			}
			return false, fmt.Errorf("seed first operator: %w", err)
		}
		ownerID = row.ID
		if _, err := tx.Exec(ctx, `UPDATE orgs SET name=$1 WHERE singleton=true AND name='Conveyor'`, identity.OrganizationName); err != nil {
			return false, fmt.Errorf("configure deployment organization: %w", err)
		}
	}
	tokenID, err := randomIdentityID("pat", 12)
	if err != nil {
		return false, err
	}
	if _, err := q.InsertDeploymentCredential(ctx, db.InsertDeploymentCredentialParams{
		ID: tokenID, UserID: ownerID, Label: "legacy API token", TokenHash: hash[:],
		Kind: string(core.CredentialUser), Scope: string(core.CredentialScopeOperator),
	}); err != nil {
		return false, fmt.Errorf("map legacy API token: %w", err)
	}
	if marked {
		if err := auditLegacyTokenLifecycle(ctx, q, tokenID, "identity.legacy_token_rotated"); err != nil {
			return false, err
		}
	}
	return commit()
}

// ProvisionIdentityUser creates or resolves one normalized account and redeems
// all of its pending workspace invitations in the same transaction. This is an
// instance-administration seam only; it is intentionally not exposed as a
// self-registration HTTP route (REQ-1/AC-1.2).
func (s *Store) ProvisionIdentityUser(ctx context.Context, email, displayName string) (IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ProvisionIdentityUser")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return IdentityUser{}, err
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return IdentityUser{}, errors.New("display name is required")
	}
	var result db.User
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var provisionErr error
		result, provisionErr = provisionIdentityUserInTx(ctx, tx, q, email, displayName, false)
		return provisionErr
	})
	if err != nil {
		return IdentityUser{}, err
	}
	return identityUser(result), nil
}

// provisionIdentityUserInTx resolves or creates the account and consumes its
// pending invitations. byLink selects sign-in link redemption, whose grants are
// attributed to the redeemed account rather than to the inviter
// (req-accounts-and-membership AC-3.1).
func provisionIdentityUserInTx(ctx context.Context, tx pgx.Tx, q *db.Queries, email, displayName string, byLink bool) (db.User, error) {
	if err := lockIdentityEmail(ctx, tx, email); err != nil {
		return db.User{}, err
	}
	if err := lockInvitedWorkspaces(ctx, tx, email); err != nil {
		return db.User{}, err
	}
	var row db.User
	err := tx.QueryRow(ctx, `SELECT id,email,display_name,status,created_at FROM users WHERE email=$1 FOR UPDATE`, email).Scan(
		&row.ID, &row.Email, &row.DisplayName, &row.Status, &row.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		userID, idErr := randomIdentityID("usr", 12)
		if idErr != nil {
			return db.User{}, idErr
		}
		row, err = q.InsertIdentityUser(ctx, db.InsertIdentityUserParams{ID: userID, Email: email, DisplayName: displayName})
	}
	if err != nil {
		return db.User{}, err
	}
	if row.Status != "active" {
		if byLink {
			// A link to a deactivated account is refused like an unknown link.
			return db.User{}, core.ErrInvalidCredential
		}
		return db.User{}, errors.New("provisioned account is deactivated")
	}
	if err := redeemWorkspaceInvitations(ctx, tx, q, row, byLink); err != nil {
		return db.User{}, err
	}
	return row, nil
}

// redeemWorkspaceInvitations turns every invitation of the account into a role
// under the rules of a direct role change. The caller holds the email lock and
// the locks of lockInvitedWorkspaces.
func redeemWorkspaceInvitations(ctx context.Context, tx pgx.Tx, q *db.Queries, user db.User, byLink bool) error {
	rows, err := tx.Query(ctx, `SELECT workspace_id,role,invited_by
		FROM workspace_membership_invitations WHERE email=$1 ORDER BY workspace_id FOR UPDATE`, user.Email)
	if err != nil {
		return fmt.Errorf("list pending workspace invitations: %w", err)
	}
	type invitation struct {
		workspaceID string
		role        core.WorkspaceRole
		invitedBy   string
	}
	var pending []invitation
	for rows.Next() {
		var item invitation
		if err := rows.Scan(&item.workspaceID, &item.role, &item.invitedBy); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range pending {
		actorID := store.UserActorID(item.invitedBy)
		if byLink {
			actorID = store.UserActorID(user.ID)
		}
		// The redemption establishes its own attributed actor, so the event
		// context binds it explicitly (component-persistence, Actor context).
		eventCtx := store.WithActor(store.WithWorkspace(ctx, item.workspaceID), store.Actor{ID: actorID, Role: core.ActorUser})
		if err := setMemberRoleTx(eventCtx, tx, q, item.workspaceID, user.ID, item.role); err != nil {
			return fmt.Errorf("redeem workspace invitation binding: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM workspace_membership_invitations
			WHERE workspace_id=$1 AND email=$2`, item.workspaceID, user.Email); err != nil {
			return fmt.Errorf("consume workspace invitation: %w", err)
		}
		payload := map[string]any{
			"workspace_id": item.workspaceID, "user_id": user.ID, "email": user.Email, "role": item.role,
			"invitation": false, "redemption": true, "granted_by": item.invitedBy,
		}
		if byLink {
			payload["invited_by"] = item.invitedBy
		}
		if err := insertWorkspaceEvent(eventCtx, q, core.Event{
			Kind: "workspace.membership_granted", ActorID: actorID, ActorRole: core.ActorUser,
			Payload: core.JSONPayload(payload),
		}); err != nil {
			return fmt.Errorf("audit workspace invitation redemption: %w", err)
		}
	}
	return nil
}

func normalizeIdentityEmail(value string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(value))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || !strings.Contains(email, "@") {
		return "", errors.New("email must be a valid normalized address")
	}
	return email, nil
}

func lockIdentityEmail(ctx context.Context, tx pgx.Tx, email string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-email:' || $1))`, email); err != nil {
		return fmt.Errorf("lock identity email: %w", err)
	}
	return nil
}

// userActorContext binds the user actor that an identity operation itself
// establishes, such as a sign-in or a session revocation.
func userActorContext(ctx context.Context, userID string) context.Context {
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser})
}

func auditLegacyTokenLifecycle(ctx context.Context, q *db.Queries, credentialID, kind string) error {
	if err := insertDeploymentEvent(store.WithActor(ctx, store.SystemActor("system")), q, db.InsertDeploymentEventParams{
		Kind: kind, ActorID: "system", ActorRole: string(core.ActorSystem),
		PayloadJson: core.JSONPayload(map[string]any{"credential_id": credentialID}), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	}); err != nil {
		return fmt.Errorf("audit legacy API token lifecycle: %w", err)
	}
	return nil
}

func auditPersonalAccessTokenLifecycle(ctx context.Context, q *db.Queries, row db.UserToken, kind string) error {
	actorUserID := row.UserID
	if credential, ok := store.CredentialFromContext(ctx); ok {
		actorUserID = credential.OwnerUserID
	}
	if err := insertDeploymentEvent(store.WithActor(ctx, store.Actor{ID: store.UserActorID(actorUserID), Role: core.ActorUser}), q, db.InsertDeploymentEventParams{
		Kind: kind, ActorID: store.UserActorID(actorUserID), ActorRole: string(core.ActorUser),
		PayloadJson: core.JSONPayload(map[string]any{"credential_id": row.ID, "label": row.Label}),
		At:          pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	}); err != nil {
		return fmt.Errorf("audit personal access token lifecycle: %w", err)
	}
	return nil
}

func (s *Store) IssuePersonalAccessToken(ctx context.Context, userID, label string) (IssuedPersonalAccessToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssuePersonalAccessToken")
	tokenID, err := randomIdentityID("pat", 12)
	if err != nil {
		return IssuedPersonalAccessToken{}, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return IssuedPersonalAccessToken{}, fmt.Errorf("generate personal access token: %w", err)
	}
	value := "cv_pat_" + tokenID + "_" + base64.RawURLEncoding.EncodeToString(secret)
	hash := sha256.Sum256([]byte(value))
	var row db.UserToken
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id=$1 FOR UPDATE`, userID).Scan(&status); err != nil {
			return notFound(err, "identity user %s", userID)
		}
		if status != "active" {
			return errors.New("cannot issue a token for a deactivated user")
		}
		scope := core.CredentialScopeUser
		var operator bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.user_id=$1 AND b.role='operator')`, userID).Scan(&operator); err != nil {
			return err
		}
		if operator {
			scope = core.CredentialScopeOperator
		}
		var insertErr error
		row, insertErr = q.InsertUserToken(ctx, db.InsertUserTokenParams{
			ID: tokenID, UserID: userID, Label: strings.TrimSpace(label), TokenHash: hash[:],
			Kind: string(core.CredentialUser), Scope: string(scope),
		})
		if insertErr != nil {
			return insertErr
		}
		return auditPersonalAccessTokenLifecycle(ctx, q, row, "identity.personal_token_issued")
	})
	if err != nil {
		return IssuedPersonalAccessToken{}, err
	}
	return IssuedPersonalAccessToken{PersonalAccessToken: personalAccessToken(row), Value: value}, nil
}

// AgentActorOwners implements store.AgentActorOwnerStore. The kind predicate
// keeps an agent:<id> actor from resolving through a person's token row, and
// revoked rows stay in scope because the acts outlive the credential.
func (s *Store) AgentActorOwners(ctx context.Context, credentialIDs []string) (map[string]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AgentActorOwners")
	owners := make(map[string]string, len(credentialIDs))
	if len(credentialIDs) == 0 {
		return owners, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT id,user_id FROM user_tokens WHERE kind='agent' AND id=ANY($1)`, credentialIDs)
	if err != nil {
		return nil, fmt.Errorf("read agent credential owners: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			return nil, fmt.Errorf("read agent credential owners: %w", err)
		}
		owners[id] = owner
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read agent credential owners: %w", err)
	}
	return owners, nil
}

func (s *Store) VerifyPersonalAccessToken(ctx context.Context, candidate string) (IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "VerifyPersonalAccessToken")
	credential, user, err := s.verifyCredential(ctx, candidate)
	if err != nil {
		return IdentityUser{}, err
	}
	if credential.Kind != core.CredentialUser {
		return IdentityUser{}, ErrInvalidPersonalAccessToken
	}
	return user, nil
}

// VerifyCredential resolves identity and scope solely from the persisted
// credential record. The presented secret is never returned or logged.
func (s *Store) VerifyCredential(ctx context.Context, candidate string) (core.AuthenticatedCredential, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "VerifyCredential")
	credential, _, err := s.verifyCredential(ctx, candidate)
	if err == nil && credential.Method == "" {
		credential.Method = core.CredentialMethodBearer
	}
	return credential, err
}

const (
	signInLinkLifetime       = 30 * time.Minute
	dashboardSessionLifetime = 7 * 24 * time.Hour
)

// IssueSignInLink rotates prior unredeemed links and only succeeds for an
// existing account or pending invitation. That predicate is the no-self-
// registration boundary. It serves only host-local issuance
// (req-invitations-and-sign-in REQ-3).
func (s *Store) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueSignInLink")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	host := &hostLinkAudit{}
	return s.issueSignInLink(ctx, email, func(tx pgx.Tx) error {
		// One link turns every pending invitation into a role, also one to an
		// archived workspace, so the read leaves none out. The assignment
		// drops whatever an earlier attempt of the transaction collected.
		rows, err := tx.Query(ctx, `SELECT workspace_id FROM workspace_membership_invitations WHERE email=$1 ORDER BY workspace_id`, email)
		if err != nil {
			return err
		}
		if host.invitedTo, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if len(host.invitedTo) > 0 {
			return nil
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE email=$1 AND status='active')`, email).Scan(&active); err != nil {
			return err
		}
		if !active {
			return store.ErrNotFound
		}
		return nil
	}, host, func(q *db.Queries) error {
		// The resend names the actor of the call and no user, because nobody
		// signs in to the server host.
		actor := store.ActorFromContext(ctx)
		for _, workspaceID := range host.invitedTo {
			if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationResentAudit); err != nil {
				return err
			}
			if err := insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{
				Kind: "workspace.invitation_resent", ActorID: actor.ID, ActorRole: actor.Role,
				Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": actor.ID}),
			}); err != nil {
				return err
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

// IssueInvitationSignInLink issues a link only while workspaceID holds a
// pending invitation for email. The check, rotation, insert, and the resend
// audit event share one transaction under the identity email lock, which
// revocation and redemption also take (component-identity-membership).
func (s *Store) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose store.SignInLinkPurpose) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueInvitationSignInLink")
	if !purpose.Valid() {
		return core.IssuedSignInLink{}, errors.New("invalid sign-in link purpose")
	}
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, fmt.Errorf("%w: workspace membership invitation", store.ErrNotFound)
	}
	var resentBy string
	if purpose == store.SignInLinkResend {
		credential, ok := store.CredentialFromContext(ctx)
		if !ok || credential.OwnerUserID == "" {
			return core.IssuedSignInLink{}, errors.New("authenticated user credential is required")
		}
		resentBy = credential.OwnerUserID
	}
	return s.issueSignInLink(ctx, email, func(tx pgx.Tx) error {
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_membership_invitations WHERE workspace_id=$1 AND email=$2)`, workspaceID, email).Scan(&pending); err != nil {
			return err
		}
		if !pending {
			return fmt.Errorf("%w: workspace membership invitation", store.ErrNotFound)
		}
		return store.RunIdentityTestHook(ctx, store.IdentityHookInvitationLinkLocked)
	}, nil, func(q *db.Queries) error {
		if purpose != store.SignInLinkResend {
			return nil
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationResentAudit); err != nil {
			return err
		}
		return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{
			Kind: "workspace.invitation_resent", ActorID: store.UserActorID(resentBy), ActorRole: core.ActorUser,
			Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": resentBy}),
		})
	})
}

// IssueMemberRecoveryLink implements store.InvitationSessionStore. The first
// read only finds the member's email, because the email names the lock that
// orders this act with a redemption, a revocation, a grant and an account
// status act. The locked read decides. It takes the workspace before the
// account, in the order those acts use, and a role change or an archive holds
// the workspace, so neither can end between the check and the commit.
func (s *Store) IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueMemberRecoveryLink")
	sentBy, err := store.RecoveryLinkSender(ctx, workspaceID)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	if !store.StorableID(userID) {
		return core.IssuedSignInLink{}, fmt.Errorf("%w: workspace member", store.ErrNotFound)
	}
	var email string
	if err := s.boundary.QueryRow(ctx, `SELECT u.email FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
		WHERE b.workspace_id=$1 AND b.user_id=$2`, workspaceID, userID).Scan(&email); err != nil {
		return core.IssuedSignInLink{}, notFound(err, "workspace member")
	}
	admitted := false
	issued, err := s.issueSignInLink(ctx, email, func(tx pgx.Tx) error {
		if err := lockLiveWorkspace(ctx, tx, workspaceID); err != nil {
			return err
		}
		var current string
		if err := tx.QueryRow(ctx, `SELECT u.email FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
			WHERE b.workspace_id=$1 AND b.user_id=$2 AND u.status='active' FOR SHARE OF u`, workspaceID, userID).Scan(&current); err != nil {
			return notFound(err, "workspace member")
		}
		if current != email {
			return fmt.Errorf("%w: workspace member", store.ErrNotFound)
		}
		admitted = true
		return nil
	}, nil, func(q *db.Queries) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookRecoveryLinkAudit); err != nil {
			return err
		}
		return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{
			Kind: store.EventMemberRecoveryLinkSent, ActorID: store.UserActorID(sentBy), ActorRole: core.ActorUser,
			Payload: core.JSONPayload(store.MemberRecoveryLinkPayload(workspaceID, userID, sentBy)),
		})
	})
	if err == nil {
		return issued, nil
	}
	if !admitted && errors.Is(err, store.ErrNotFound) {
		return core.IssuedSignInLink{}, err
	}
	return core.IssuedSignInLink{Email: email}, err
}

// issueSignInLink holds the identity email lock, runs admit, rotates earlier
// unredeemed links, stores the new hash, appends identity.signin_link_issued,
// and then runs audit, all in one transaction. host is nil for every issuance
// except the one on the server host, whose admit fills it.
func (s *Store) issueSignInLink(ctx context.Context, email string, admit func(pgx.Tx) error, host *hostLinkAudit, audit func(*db.Queries) error) (core.IssuedSignInLink, error) {
	id, err := randomIdentityID("sil", 12)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return core.IssuedSignInLink{}, err
	}
	value := "cv_signin_" + id + "_" + base64.RawURLEncoding.EncodeToString(secret)
	hash := sha256.Sum256([]byte(value))
	expires := time.Now().UTC().Add(signInLinkLifetime)
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockIdentityEmail(ctx, tx, email); err != nil {
			return err
		}
		if err := admit(tx); err != nil {
			return err
		}
		var userID *string
		var uid string
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email=$1 AND status='active'`, email).Scan(&uid); err == nil {
			userID = &uid
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE invitation_signin_tokens SET redeemed_at=COALESCE(redeemed_at,now()) WHERE email=$1 AND redeemed_at IS NULL`, email); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO invitation_signin_tokens(id,email,user_id,token_hash,expires_at) VALUES($1,$2,$3,$4,$5)`, id, email, userID, hash[:], expires); err != nil {
			return err
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookSignInLinkStored); err != nil {
			return err
		}
		payload := map[string]any{"signin_link_id": id, "email": email}
		if host != nil && len(host.invitedTo) == 0 {
			payload["source"] = "host"
		}
		actor := store.ActorFromContext(ctx)
		if err := insertDeploymentEvent(ctx, q, db.InsertDeploymentEventParams{Kind: "identity.signin_link_issued", ActorID: actor.ID, ActorRole: string(actor.Role), PayloadJson: core.JSONPayload(payload), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}}); err != nil {
			return err
		}
		return audit(q)
	})
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	return core.IssuedSignInLink{Email: email, Value: value, ExpiresAt: expires}, nil
}

// RedeemSignInLink consumes the link and creates its browser session in one
// transaction. Concurrent or repeated redemption therefore has one winner.
func (s *Store) RedeemSignInLink(ctx context.Context, candidate string) (core.DashboardSession, core.IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RedeemSignInLink")
	hash := sha256.Sum256([]byte(candidate))
	var session core.DashboardSession
	var user core.IdentityUser
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var linkID, email string
		var userID *string
		// Take the email lock before any token-row lock, the same order
		// issuance uses, so redemption cannot deadlock against a concurrent
		// issuance or resend. The conditional UPDATE still decides the winner.
		if err := tx.QueryRow(ctx, `SELECT email FROM invitation_signin_tokens WHERE token_hash=$1`, hash[:]).Scan(&email); err != nil {
			return unusableLink(err)
		}
		if err := lockIdentityEmail(ctx, tx, email); err != nil {
			return err
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookSignInRedeemLocked); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE invitation_signin_tokens SET redeemed_at=now() WHERE token_hash=$1 AND redeemed_at IS NULL AND expires_at>now() RETURNING id,email,user_id`, hash[:]).Scan(&linkID, &email, &userID); err != nil {
			return unusableLink(err)
		}
		named := userID != nil
		if !named {
			row, err := provisionIdentityUserInTx(ctx, tx, q, email, email, true)
			if err != nil {
				return err
			}
			uid := row.ID
			userID = &uid
			if _, err = tx.Exec(ctx, `UPDATE invitation_signin_tokens SET user_id=$1 WHERE id=$2`, uid, linkID); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT id,email,display_name,status,created_at FROM users WHERE id=$1 AND status='active'`, *userID).Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &user.CreatedAt); err != nil {
			return unusableLink(err)
		}
		if named {
			// An account that was off at the grant still has invitations, and
			// this link is the act that accepts them. The email lock already
			// orders this step with a grant, a revocation and a deactivation.
			if err := lockInvitedWorkspaces(ctx, tx, email); err != nil {
				return err
			}
			if err := redeemWorkspaceInvitations(ctx, tx, q, db.User{ID: user.ID, Email: user.Email}, true); err != nil {
				return err
			}
		}
		var mintErr error
		session, mintErr = mintDashboardSession(ctx, tx, *userID, true)
		if mintErr != nil {
			return mintErr
		}
		at := pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}
		if eventErr := insertDeploymentEvent(userActorContext(ctx, *userID), q, db.InsertDeploymentEventParams{Kind: "identity.signin_link_redeemed", ActorID: store.UserActorID(*userID), ActorRole: string(core.ActorUser), PayloadJson: core.JSONPayload(map[string]any{"signin_link_id": linkID}), At: at}); eventErr != nil {
			return eventErr
		}
		return insertDeploymentEvent(userActorContext(ctx, *userID), q, db.InsertDeploymentEventParams{Kind: "identity.dashboard_session_created", ActorID: store.UserActorID(*userID), ActorRole: string(core.ActorUser), PayloadJson: core.JSONPayload(map[string]any{"session_id": session.ID}), At: at})
	})
	if err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	return session, user, nil
}

// unusableLink answers a missing link row or a missing active account as an
// invalid link. Every other error stays a failure of the store, so an outage
// never reads as a refused link.
func unusableLink(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return core.ErrInvalidCredential
	}
	return err
}

// SignInWithPassword never provisions an account. Missing, deactivated, and
// passwordless accounts all take the same Argon2id path and return the same
// credential error as an incorrect password (REQ-10/AC-10.2, AC-10.5).
func (s *Store) SignInWithPassword(ctx context.Context, email, password string) (core.DashboardSession, core.IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SignInWithPassword")
	normalized, normalizeErr := normalizeIdentityEmail(email)
	dummyHash := fixedDummyPasswordHash()
	encoded := dummyHash
	var candidateID string
	if normalizeErr == nil {
		var stored *string
		if err := s.boundary.QueryRow(ctx, `SELECT id,password_hash FROM users WHERE email=$1 AND status='active'`, normalized).Scan(&candidateID, &stored); err == nil && stored != nil {
			encoded = *stored
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return core.DashboardSession{}, core.IdentityUser{}, err
		}
	}
	if !verifyPassword(encoded, password) || encoded == dummyHash {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}

	var session core.DashboardSession
	var user core.IdentityUser
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var current *string
		if err := tx.QueryRow(ctx, `SELECT id,email,display_name,status,created_at,password_hash FROM users WHERE id=$1 AND status='active' FOR UPDATE`, candidateID).Scan(&user.ID, &user.Email, &user.DisplayName, &user.Status, &user.CreatedAt, &current); err != nil {
			return err
		}
		if current == nil || subtle.ConstantTimeCompare([]byte(*current), []byte(encoded)) != 1 {
			return core.ErrInvalidCredential
		}
		var err error
		session, err = mintDashboardSession(ctx, tx, user.ID, false)
		if err != nil {
			return err
		}
		return insertDeploymentEvent(userActorContext(ctx, user.ID), q, db.InsertDeploymentEventParams{Kind: "identity.dashboard_session_created", ActorID: store.UserActorID(user.ID), ActorRole: string(core.ActorUser), PayloadJson: core.JSONPayload(map[string]any{"session_id": session.ID, "method": "password"}), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}})
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, core.ErrInvalidCredential) {
			return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
		}
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	return session, user, nil
}

// SetOwnPassword binds both the user and session IDs supplied by the verified
// cookie. Link-established sessions authorize recovery; every other session
// must prove the current password when one is already present (AC-10.4-10.6).
func (s *Store) SetOwnPassword(ctx context.Context, userID, sessionID, currentPassword, newPassword string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "SetOwnPassword")
	if !validNewPassword(newPassword) {
		return store.ErrInvalidPassword
	}
	encoded, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var existing *string
		var establishedByLink bool
		if err := tx.QueryRow(ctx, `SELECT u.password_hash,s.established_by_link
			FROM users u JOIN dashboard_sessions s ON s.user_id=u.id
			WHERE u.id=$1 AND u.status='active' AND s.id=$2 AND s.revoked_at IS NULL AND s.expires_at>now()
			FOR UPDATE OF u,s`, userID, sessionID).Scan(&existing, &establishedByLink); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return core.ErrInvalidCredential
			}
			return err
		}
		if existing != nil && !establishedByLink && !verifyPassword(*existing, currentPassword) {
			return store.ErrInvalidCurrentPassword
		}
		kind := "identity.password_set"
		if existing != nil {
			kind = "identity.password_changed"
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, userID, encoded); err != nil {
			return err
		}
		return insertDeploymentEvent(userActorContext(ctx, userID), q, db.InsertDeploymentEventParams{Kind: kind, ActorID: store.UserActorID(userID), ActorRole: string(core.ActorUser), PayloadJson: core.JSONPayload(map[string]any{"session_id": sessionID}), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}})
	})
}

func mintDashboardSession(ctx context.Context, tx pgx.Tx, userID string, establishedByLink bool) (core.DashboardSession, error) {
	sid, err := randomIdentityID("ses", 12)
	if err != nil {
		return core.DashboardSession{}, err
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return core.DashboardSession{}, err
	}
	value := "cv_session_" + sid + "_" + base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(value))
	expires := time.Now().UTC().Add(dashboardSessionLifetime)
	if _, err = tx.Exec(ctx, `INSERT INTO dashboard_sessions(id,user_id,session_hash,expires_at,established_by_link) VALUES($1,$2,$3,$4,$5)`, sid, userID, hash[:], expires, establishedByLink); err != nil {
		return core.DashboardSession{}, err
	}
	return core.DashboardSession{ID: sid, UserID: userID, Value: value, ExpiresAt: expires}, nil
}

// dashboardSessionRefreshInterval bounds how often verification writes a
// session. A session used within it is verified by a read alone, so the
// seven-day sliding expiry keeps at most this much slack
// (component-identity-membership).
const dashboardSessionRefreshInterval = 5 * time.Minute

// dashboardSessionRead is one verification read of a live session.
type dashboardSessionRead struct {
	id, userID                         string
	establishedByLink, operator, stale bool
}

// readDashboardSession reads a live session by its unique hash without
// locking: unrevoked, unexpired by the database clock, and owned by an active
// user. It derives operator scope from live bindings and reports whether the
// last use is older than the refresh interval by the database clock.
func (s *Store) readDashboardSession(ctx context.Context, hash []byte) (dashboardSessionRead, error) {
	var r dashboardSessionRead
	err := s.boundary.QueryRow(ctx, `SELECT s.id,s.user_id,s.established_by_link,COALESCE(s.last_used_at,s.created_at)<now()-$2::bigint*interval '1 microsecond',EXISTS(SELECT 1 FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.user_id=s.user_id AND b.role='operator') FROM dashboard_sessions s JOIN users u ON u.id=s.user_id WHERE s.session_hash=$1 AND s.revoked_at IS NULL AND s.expires_at>now() AND u.status='active'`,
		hash, dashboardSessionRefreshInterval.Microseconds()).Scan(&r.id, &r.userID, &r.establishedByLink, &r.stale, &r.operator)
	if errors.Is(err, pgx.ErrNoRows) {
		return dashboardSessionRead{}, core.ErrInvalidCredential
	}
	return r, err
}

// VerifyDashboardSession reads before it writes. A stale session gets one
// conditional UPDATE that repeats every validity predicate; the call whose
// UPDATE changes the row returns the stored expiry, and a call whose UPDATE
// changes nothing rereads the session and succeeds without refresh output or
// fails as invalid (component-identity-membership).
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
		err = s.boundary.QueryRow(ctx, `UPDATE dashboard_sessions s SET last_used_at=now(),expires_at=now()+$3::bigint*interval '1 microsecond' FROM users u WHERE s.id=$1 AND s.user_id=u.id AND u.status='active' AND s.revoked_at IS NULL AND s.expires_at>now() AND COALESCE(s.last_used_at,s.created_at)<now()-$2::bigint*interval '1 microsecond' RETURNING s.expires_at`,
			session.id, dashboardSessionRefreshInterval.Microseconds(), dashboardSessionLifetime.Microseconds()).Scan(&refreshed)
		switch {
		case err == nil:
			if err = store.RunIdentityTestHook(ctx, store.IdentityHookSessionRefreshed); err != nil {
				return core.AuthenticatedCredential{}, err
			}
		case errors.Is(err, pgx.ErrNoRows):
			// A concurrent verification refreshed first, or the session lost
			// its validity in between; the reread decides which.
			if session, err = s.readDashboardSession(ctx, hash[:]); err != nil {
				return core.AuthenticatedCredential{}, err
			}
		default:
			return core.AuthenticatedCredential{}, err
		}
	}
	scope := core.CredentialScopeUser
	if session.operator {
		scope = core.CredentialScopeOperator
	}
	return core.AuthenticatedCredential{ID: session.id, OwnerUserID: session.userID, Kind: core.CredentialUser, Scope: scope, Method: core.CredentialMethodSession, SessionExpiresAt: refreshed.UTC(), SessionEstablishedByLink: session.establishedByLink}, nil
}

func (s *Store) RevokeDashboardSession(ctx context.Context, userID, sessionID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeDashboardSession")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		result, err := tx.Exec(ctx, `UPDATE dashboard_sessions SET revoked_at=COALESCE(revoked_at,now()) WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL`, sessionID, userID)
		if err != nil {
			return err
		}
		if result.RowsAffected() != 1 {
			return store.ErrNotFound
		}
		return insertDeploymentEvent(userActorContext(ctx, userID), q, db.InsertDeploymentEventParams{Kind: "identity.dashboard_session_revoked", ActorID: store.UserActorID(userID), ActorRole: string(core.ActorUser), PayloadJson: core.JSONPayload(map[string]any{"session_id": sessionID}), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true}})
	})
}

func (s *Store) RecordInvitationDelivery(ctx context.Context, email, outcome string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordInvitationDelivery")
	if outcome != "sent" && outcome != "failed" && outcome != "fallback" {
		return errors.New("invalid invitation delivery outcome")
	}
	actor := store.ActorFromContext(ctx)
	return insertDeploymentEvent(ctx, s.queries, db.InsertDeploymentEventParams{
		Kind: "identity.invitation_delivery_" + outcome, ActorID: actor.ID, ActorRole: string(actor.Role),
		PayloadJson: core.JSONPayload(map[string]any{"email": email}), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
}

// credentialUseGranularity bounds how often bearer verification writes a
// credential row: a credential used within it is verified by a read alone,
// so last_used_at is accurate to this interval (component-identity-membership).
const credentialUseGranularity = time.Minute

// credentialRead is one verification read of a live bearer credential.
type credentialRead struct {
	credential core.AuthenticatedCredential
	user       IdentityUser
	stale      bool
}

// readCredential reads a live credential by its unique hash without locking:
// unrevoked, of kind user, and owned by an active user. A stored agent row is
// refused with the same error as an unknown credential, so the refusal carries
// no kind-specific code (req-security-boundaries AC-1.3; DEC-116(3)). It reports
// whether last_used_at is unset or older than the stamp interval by the database
// clock.
func (s *Store) readCredential(ctx context.Context, hash []byte) (credentialRead, error) {
	var r credentialRead
	var stored []byte
	var revoked pgtype.Timestamptz
	var kind, scope, label string
	err := s.boundary.QueryRow(ctx, `SELECT t.id,t.user_id,t.kind,t.scope,t.label,t.token_hash,t.revoked_at,u.email,u.display_name,u.status,t.last_used_at IS NULL OR t.last_used_at<now()-$2::bigint*interval '1 microsecond' FROM user_tokens t JOIN users u ON u.id=t.user_id WHERE t.token_hash=$1`,
		hash, credentialUseGranularity.Microseconds()).Scan(&r.credential.ID, &r.credential.OwnerUserID, &kind, &scope, &label, &stored, &revoked, &r.user.Email, &r.user.DisplayName, &r.user.Status, &r.stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return credentialRead{}, ErrInvalidPersonalAccessToken
	}
	if err != nil {
		return credentialRead{}, err
	}
	if subtle.ConstantTimeCompare(stored, hash) != 1 || revoked.Valid || kind != string(core.CredentialUser) || r.user.Status != "active" {
		return credentialRead{}, ErrInvalidPersonalAccessToken
	}
	r.user.ID = r.credential.OwnerUserID
	r.credential.Kind, r.credential.Scope = core.CredentialKind(kind), core.CredentialScope(scope)
	return r, nil
}

// verifyCredential reads before it writes. Every call's read refuses a
// revocation or deactivation that completed first. A stale credential gets
// one conditional UPDATE that repeats every validity predicate; a call whose
// UPDATE changes nothing rereads, because a concurrent call stamped first or
// the credential lost its validity in between (component-identity-membership;
// req-security-boundaries AC-2.1, AC-2.3).
func (s *Store) verifyCredential(ctx context.Context, candidate string) (core.AuthenticatedCredential, IdentityUser, error) {
	hash := sha256.Sum256([]byte(candidate))
	read, err := s.readCredential(ctx, hash[:])
	if err != nil {
		return core.AuthenticatedCredential{}, IdentityUser{}, err
	}
	if err = store.RunIdentityTestHook(ctx, store.IdentityHookCredentialRead); err != nil {
		return core.AuthenticatedCredential{}, IdentityUser{}, err
	}
	if read.stale {
		if err = store.RunIdentityTestHook(ctx, store.IdentityHookCredentialStamping); err != nil {
			return core.AuthenticatedCredential{}, IdentityUser{}, err
		}
		tag, err := s.boundary.Exec(ctx, `UPDATE user_tokens t SET last_used_at=now() FROM users u WHERE t.id=$1 AND t.token_hash=$2 AND t.user_id=u.id AND u.status='active' AND t.revoked_at IS NULL AND (t.last_used_at IS NULL OR t.last_used_at<now()-$3::bigint*interval '1 microsecond')`,
			read.credential.ID, hash[:], credentialUseGranularity.Microseconds())
		if err != nil {
			return core.AuthenticatedCredential{}, IdentityUser{}, err
		}
		if tag.RowsAffected() == 1 {
			if err = store.RunIdentityTestHook(ctx, store.IdentityHookCredentialStamped); err != nil {
				return core.AuthenticatedCredential{}, IdentityUser{}, err
			}
		} else if read, err = s.readCredential(ctx, hash[:]); err != nil {
			// A concurrent verification stamped first, or the credential
			// lost its validity in between; the reread decides which.
			return core.AuthenticatedCredential{}, IdentityUser{}, err
		}
	}
	return read.credential, read.user, nil
}

func (s *Store) RevokePersonalAccessToken(ctx context.Context, tokenID string) (PersonalAccessToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokePersonalAccessToken")
	var row db.UserToken
	err := s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		var revokeErr error
		row, revokeErr = q.RevokeUserToken(ctx, tokenID)
		if revokeErr != nil {
			return revokeErr
		}
		return auditPersonalAccessTokenLifecycle(ctx, q, row, "identity.personal_token_revoked")
	})
	if err != nil {
		return PersonalAccessToken{}, notFound(err, "personal access token %s", tokenID)
	}
	return personalAccessToken(row), nil
}

// ListOwnPersonalAccessTokens returns the caller's human credentials without
// their values: the query selects no hash column, and the cleartext value only
// ever existed in the issuance response (REQ-2, req-security-boundaries AC-2.1).
func (s *Store) ListOwnPersonalAccessTokens(ctx context.Context, userID string) ([]PersonalAccessToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListOwnPersonalAccessTokens")
	rows, err := s.queries.ListOwnUserTokens(ctx, userID)
	if err != nil {
		return nil, err
	}
	items := make([]PersonalAccessToken, 0, len(rows))
	for _, row := range rows {
		items = append(items, listedPersonalAccessToken(row))
	}
	return items, nil
}

// IssueOwnPersonalAccessToken mints a credential for the caller through the
// existing opaque-hash issuer; self-service adds no second issuance path.
func (s *Store) IssueOwnPersonalAccessToken(ctx context.Context, userID, label string) (IssuedPersonalAccessToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueOwnPersonalAccessToken")
	return s.IssuePersonalAccessToken(ctx, userID, label)
}

// RevokeOwnPersonalAccessToken revokes a credential the caller owns. Ownership
// is a predicate of the statement rather than a check around it, so another
// user's token is reported exactly like a token that does not exist.
func (s *Store) RevokeOwnPersonalAccessToken(ctx context.Context, userID, tokenID string) (PersonalAccessToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeOwnPersonalAccessToken")
	var row db.UserToken
	err := s.inTx(ctx, func(_ pgx.Tx, q *db.Queries) error {
		var revokeErr error
		row, revokeErr = q.RevokeOwnUserToken(ctx, db.RevokeOwnUserTokenParams{ID: tokenID, UserID: userID})
		if revokeErr != nil {
			return revokeErr
		}
		return auditPersonalAccessTokenLifecycle(ctx, q, row, "identity.personal_token_revoked")
	})
	if err != nil {
		return PersonalAccessToken{}, notFound(err, "personal access token %s", tokenID)
	}
	return personalAccessToken(row), nil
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
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// Every status act takes the bootstrap lock first. Two acts on two
		// operators of one workspace therefore run one after the other, and the
		// second one sees that the workspace lost its first operator. The email
		// lock orders the act with a grant, a redemption, and an invitation.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('conveyor:identity-bootstrap'))"); err != nil {
			return fmt.Errorf("lock identity bootstrap: %w", err)
		}
		if err := lockIdentityEmail(ctx, tx, email); err != nil {
			return err
		}
		ownerID, ownerActive, err := lockDeploymentOwner(ctx, tx)
		if err != nil {
			return err
		}
		if callerID != "" && (!ownerActive || ownerID != callerID) {
			return store.ErrInstanceAdministrationRequired
		}
		if status == store.AccountDeactivated {
			if err := lockOperatedWorkspaces(ctx, tx, email); err != nil {
				return err
			}
		}
		var userID, current string
		if err := tx.QueryRow(ctx, `SELECT id,status FROM users WHERE email=$1 FOR UPDATE`, email).Scan(&userID, &current); err != nil {
			return notFound(err, "account")
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookAccountStatusLocked); err != nil {
			return err
		}
		if status == store.AccountDeactivated && ownerActive && ownerID == userID {
			return store.ErrInstanceAdministratorProtected
		}
		if current != status {
			if _, err := tx.Exec(ctx, `UPDATE users SET status=$2 WHERE id=$1`, userID, status); err != nil {
				return fmt.Errorf("change account status: %w", err)
			}
		}
		if status == store.AccountDeactivated {
			if err := revokeIssuerWorkOrderTokensTx(ctx, tx, userID, time.Now().UTC()); err != nil {
				return err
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
			actor := store.ActorFromContext(ctx)
			if err := insertDeploymentEvent(ctx, q, db.InsertDeploymentEventParams{
				Kind: kind, ActorID: actor.ID, ActorRole: string(actor.Role),
				PayloadJson: core.JSONPayload(payload), At: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
			}); err != nil {
				return fmt.Errorf("audit account status: %w", err)
			}
		}
		result = store.NewAccountStatusResult(status, vacancies)
		return nil
	})
	if err != nil {
		return store.AccountStatusResult{}, err
	}
	return result, nil
}

// lockDeploymentOwner locks the deployment marker and its owner, and returns
// the owner. A share lock keeps both unchanged and still lets another
// transaction refer to the owner, so a grant to the owner that already holds a
// workspace never waits here for an act that needs the workspace.
func lockDeploymentOwner(ctx context.Context, tx pgx.Tx) (string, bool, error) {
	var ownerID, status string
	err := tx.QueryRow(ctx, `SELECT u.id,u.status FROM user_tokens t JOIN users u ON u.id=t.user_id
		WHERE t.deployment_credential FOR SHARE OF t,u`).Scan(&ownerID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lock deployment owner: %w", err)
	}
	return ownerID, status == store.AccountActive, nil
}

// lockInvitedWorkspaces locks, in ID order, each workspace that invites the
// address, archived ones too, because the use of the invitations can lower a
// role there. A direct role change takes the same lock. The caller holds the
// email lock, so no invitation can join the set, and it locks no account row
// yet, which is the order that a deactivation keeps.
func lockInvitedWorkspaces(ctx context.Context, tx pgx.Tx, email string) error {
	rows, err := tx.Query(ctx, `SELECT workspace_id FROM workspace_membership_invitations WHERE email=$1 ORDER BY workspace_id`, email)
	if err != nil {
		return fmt.Errorf("list invited workspaces: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list invited workspaces: %w", err)
	}
	for _, id := range ids {
		if _, _, err := lockWorkspaceState(ctx, tx, id); err != nil {
			return fmt.Errorf("lock invited workspace: %w", err)
		}
	}
	return nil
}

// lockOperatedWorkspaces locks, in ID order, each workspace that the account
// operates, so no role there changes and no archive or restore happens before
// the act commits. An archived workspace is locked too, because a restore would
// otherwise change the answer. It runs before
// the account's own row is locked: a transaction that writes a role or a task
// takes the workspace first and the person after it.
func lockOperatedWorkspaces(ctx context.Context, tx pgx.Tx, email string) error {
	rows, err := tx.Query(ctx, `SELECT w.id FROM workspaces w WHERE w.id IN (
			SELECT b.workspace_id FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
			WHERE u.email=$1 AND b.role='operator'
		) ORDER BY w.id FOR UPDATE OF w`, email)
	if err != nil {
		return fmt.Errorf("lock operated workspaces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("lock operated workspaces: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("lock operated workspaces: %w", err)
	}
	return nil
}

// accountVacancies returns each live workspace that targetID operates and that
// has no active operator. Nobody can work in an archived workspace, so it is
// neither named nor counted.
func accountVacancies(ctx context.Context, tx pgx.Tx, targetID, callerID string) ([]store.AccountVacancy, error) {
	rows, err := tx.Query(ctx, `SELECT b.workspace_id,
			EXISTS (SELECT 1 FROM workspace_role_bindings c WHERE c.workspace_id=b.workspace_id AND c.user_id=$2)
		FROM workspace_role_bindings b`+liveWorkspaceJoin+`
		WHERE b.user_id=$1 AND b.role='operator' AND NOT EXISTS (
			SELECT 1 FROM workspace_role_bindings o JOIN users u ON u.id=o.user_id
			WHERE o.workspace_id=b.workspace_id AND o.role='operator' AND u.status='active'
		)`, targetID, callerID)
	if err != nil {
		return nil, fmt.Errorf("read workspaces without an active operator: %w", err)
	}
	defer rows.Close()
	var vacancies []store.AccountVacancy
	for rows.Next() {
		var vacancy store.AccountVacancy
		if err := rows.Scan(&vacancy.WorkspaceID, &vacancy.Visible); err != nil {
			return nil, fmt.Errorf("read workspaces without an active operator: %w", err)
		}
		vacancies = append(vacancies, vacancy)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read workspaces without an active operator: %w", err)
	}
	return vacancies, nil
}

func (s *Store) DeactivateIdentityUser(ctx context.Context, userID string) (IdentityUser, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DeactivateIdentityUser")
	var row db.User
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := tx.QueryRow(ctx, `UPDATE users SET status='deactivated' WHERE id=$1
			RETURNING id,email,display_name,status,created_at`, userID).Scan(
			&row.ID, &row.Email, &row.DisplayName, &row.Status, &row.CreatedAt,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return IdentityUser{}, notFound(err, "identity user %s", userID)
	}
	return identityUser(row), nil
}

func randomIdentityID(prefix string, size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate %s identity: %w", prefix, err)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(raw), nil
}

func identityUser(row db.User) IdentityUser {
	return IdentityUser{ID: row.ID, Email: row.Email, DisplayName: row.DisplayName, Status: row.Status, CreatedAt: row.CreatedAt.Time}
}

func personalAccessToken(row db.UserToken) PersonalAccessToken {
	return credentialLifecycle(
		PersonalAccessToken{ID: row.ID, UserID: row.UserID, Label: row.Label, CreatedAt: row.CreatedAt.Time},
		row.LastUsedAt, row.RevokedAt,
	)
}

func listedPersonalAccessToken(row db.ListOwnUserTokensRow) PersonalAccessToken {
	return credentialLifecycle(
		PersonalAccessToken{
			ID: row.ID, UserID: row.UserID, Label: row.Label,
			DeploymentCredential: row.DeploymentCredential, CreatedAt: row.CreatedAt.Time,
		},
		row.LastUsedAt, row.RevokedAt,
	)
}

func credentialLifecycle(item PersonalAccessToken, lastUsedAt, revokedAt pgtype.Timestamptz) PersonalAccessToken {
	if lastUsedAt.Valid {
		value := lastUsedAt.Time
		item.LastUsedAt = &value
	}
	if revokedAt.Valid {
		value := revokedAt.Time
		item.RevokedAt = &value
	}
	return item
}
