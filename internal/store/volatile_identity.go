package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Volatile identity state is used only by the explicitly selected test backend.

type identityUser struct {
	core.IdentityUser
	PasswordHash string `json:"password_hash,omitempty"`
}

// retiredAgentCredentialKind names the kind of a stored row from the retired
// agent credential class. Nothing issues it, and verification refuses it
// (DEC-116(1), (3)).
const retiredAgentCredentialKind core.CredentialKind = "agent"

type identityCredential struct {
	ID                   string               `json:"id"`
	UserID               string               `json:"user_id"`
	Label                string               `json:"label"`
	TokenHash            []byte               `json:"token_hash"`
	Kind                 core.CredentialKind  `json:"kind"`
	Scope                core.CredentialScope `json:"scope"`
	DeploymentCredential bool                 `json:"deployment_credential"`
	CreatedAt            time.Time            `json:"created_at"`
	LastUsedAt           *time.Time           `json:"last_used_at,omitempty"`
	RevokedAt            *time.Time           `json:"revoked_at,omitempty"`
}

type signInLink struct {
	ID         string     `json:"id"`
	Email      string     `json:"email"`
	UserID     string     `json:"user_id,omitempty"`
	TokenHash  []byte     `json:"token_hash"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RedeemedAt *time.Time `json:"redeemed_at,omitempty"`
}

type dashboardSession struct {
	ID                string     `json:"id"`
	UserID            string     `json:"user_id"`
	SessionHash       []byte     `json:"session_hash"`
	ExpiresAt         time.Time  `json:"expires_at"`
	LastUsedAt        time.Time  `json:"last_used_at"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty"`
	EstablishedByLink bool       `json:"established_by_link"`
}

type workspaceBinding struct {
	Role      core.WorkspaceRole `json:"role"`
	CreatedAt time.Time          `json:"created_at"`
}

type workspaceInvitation struct {
	Role      core.WorkspaceRole `json:"role"`
	InvitedBy string             `json:"invited_by"`
	CreatedAt time.Time          `json:"created_at"`
}

// gitHubAppKeyRecord is a sealed workspace GitHub App private key. Owner is
// the AEAD's additional data (workspace-app:<workspace_id>), so a key cannot
// be replayed under another workspace (DEC-59 clause 2). The JSON names are
// unchanged from the pre-rename record.
type gitHubAppKeyRecord struct {
	Owner      string    `json:"owner"`
	Nonce      []byte    `json:"nonce"`
	Ciphertext []byte    `json:"ciphertext"`
	AppSlug    string    `json:"forge_login"`
	StoredAt   time.Time `json:"stored_at"`
}

const (
	signInLinkLifetime       = 30 * time.Minute
	dashboardSessionLifetime = 7 * 24 * time.Hour
	// credentialUseGranularity bounds how often a verification writes: the
	// last-used timestamp moves at most once per interval, so a busy
	// credential does not append a state event per request.
	credentialUseGranularity = time.Minute
	// dashboardSessionRefreshInterval bounds how often verification extends
	// a dashboard session, separately from credentialUseGranularity: a
	// session used within it is verified by a read alone, so the seven-day
	// sliding expiry keeps at most this much slack
	// (component-identity-membership).
	dashboardSessionRefreshInterval = 5 * time.Minute
)

func normalizeIdentityEmail(value string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(value))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || !strings.Contains(email, "@") {
		return "", errors.New("email must be a valid normalized address")
	}
	return email, nil
}

func randomIdentityID(prefix string, size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate %s identity: %w", prefix, err)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(raw), nil
}

func randomSecret(prefix, id string) (value string, hash []byte, err error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", nil, fmt.Errorf("generate %s secret: %w", prefix, err)
	}
	value = prefix + id + "_" + base64.RawURLEncoding.EncodeToString(secret)
	sum := sha256.Sum256([]byte(value))
	return value, sum[:], nil
}

func timePtr(t time.Time) *time.Time { return &t }

func (m *volatileMemory) userActive(userID string) bool {
	user, ok := m.users[userID]
	return ok && user.Status == "active"
}

// memberActive reports whether a bound user may act: an unknown account
// (a membership seeded without one) counts as active, a deactivated one
// does not.
func (m *volatileMemory) memberActive(userID string) bool {
	user, ok := m.users[userID]
	return !ok || user.Status == "active"
}

func (m *volatileMemory) userByEmail(email string) (identityUser, bool) {
	for _, user := range m.users {
		if user.Email == email {
			return user, true
		}
	}
	return identityUser{}, false
}

// hasOperatorBinding reports whether the user is an operator of at least one
// workspace that is not archived.
func (m *volatileMemory) hasOperatorBinding(userID string) bool {
	for key, binding := range m.memberships {
		if key.id == userID && binding.Role == core.WorkspaceRoleOperator && !m.archivedLocked(key.workspace) {
			return true
		}
	}
	return false
}

// operatorCount counts the stored operator roles, also in an archived
// workspace, because it guards the last stored role and grants nothing.
func (m *volatileMemory) operatorCount(workspaceID string) int {
	count := 0
	for key, binding := range m.memberships {
		if key.workspace == workspaceID && binding.Role == core.WorkspaceRoleOperator {
			count++
		}
	}
	return count
}

// deploymentEventLocked records an audit event that belongs to no workspace.
func (m *volatileMemory) deploymentEventLocked(ctx context.Context, kind string, payload any) core.Event {
	actor := ActorFromContext(ctx)
	return m.recordEventLocked(actor, "", core.Event{Kind: kind, ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(payload), At: time.Now().UTC()})
}

func (m *volatileMemory) userEventLocked(userID, kind string, payload any) core.Event {
	actor := Actor{ID: UserActorID(userID), Role: core.ActorUser}
	return m.recordEventLocked(actor, "", core.Event{Kind: kind, ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(payload), At: time.Now().UTC()})
}

// workspaceEventLocked records an event in the named workspace, whatever
// workspace the call itself ran in.
func (m *volatileMemory) workspaceEventLocked(ctx context.Context, workspaceID string, event core.Event) core.Event {
	actor := ActorFromContext(ctx)
	if event.ActorID == "" {
		event.ActorID = actor.ID
	}
	if event.ActorRole == "" {
		event.ActorRole = actor.Role
	}
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	if event.Payload == nil {
		event.Payload = core.JSONPayload(struct{}{})
	}
	return m.recordEventLocked(actor, workspaceID, event)
}

// GetCallerIdentity implements CallerIdentityStore.
func (m *volatileMemory) GetCallerIdentity(_ context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	user, ok := m.users[userID]
	if !ok || user.Status != "active" {
		return core.CallerIdentity{}, ErrNotFound
	}
	identity := core.CallerIdentity{ID: user.ID, Email: user.Email, DisplayName: user.DisplayName}
	if workspaceID != "" {
		binding, member := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
		if !member || m.archivedLocked(workspaceID) {
			return core.CallerIdentity{}, ErrNotFound
		}
		identity.Role = binding.Role
	}
	return identity, nil
}

// SetOwnDisplayName implements OwnProfileStore.
func (m *volatileMemory) SetOwnDisplayName(ctx context.Context, userID, sessionID, displayName string) (core.CallerIdentity, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.CallerIdentity{}, err
	}
	m.lock()
	defer m.unlock()
	user, ok := m.users[userID]
	if !ok || user.Status != "active" || !m.sessionLive(sessionID, userID, time.Now().UTC()) {
		return core.CallerIdentity{}, core.ErrInvalidCredential
	}
	user.DisplayName = displayName
	m.users[userID] = user
	m.deploymentEventLocked(ctx, "identity.display_name_changed", map[string]any{"user_id": userID, "session_id": sessionID})
	return core.CallerIdentity{ID: user.ID, Email: user.Email, DisplayName: user.DisplayName}, nil
}

func (m *volatileMemory) sessionLive(sessionID, userID string, now time.Time) bool {
	session, ok := m.sessions[sessionID]
	return ok && session.UserID == userID && session.RevokedAt == nil && session.ExpiresAt.After(now)
}

// BootstrapIdentity maps the configured deployment token to the
// instance-administration principal: the owner of the sole
// deployment_credential marker. A live marker keeps its owner across restart,
// configuration change, and rotation; a deployment without a marker takes the
// configured first operator. It never writes a workspace binding, so
// membership decisions survive every restart (DEC-75(3), DEC-75(4)).
func (m *volatileMemory) BootstrapIdentity(ctx context.Context, identity config.FirstOperatorIdentity, legacyToken string) (bool, error) {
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
	m.lock()
	defer m.unlock()
	if err := RunIdentityTestHook(ctx, IdentityHookBootstrapLocked); err != nil {
		return false, err
	}
	// The volatile backend commits by mutating maps, so every write is staged
	// and applied only after the before-commit hook succeeds.
	var apply []func()
	hash := sha256.Sum256([]byte(legacyToken))
	var legacy *identityCredential
	for id := range m.credentials {
		credential := m.credentials[id]
		if credential.DeploymentCredential {
			legacy = &credential
			break
		}
	}
	sameHash := legacy != nil && subtle.ConstantTimeCompare(legacy.TokenHash, hash[:]) == 1
	if legacy != nil && legacy.RevokedAt != nil && sameHash {
		return false, errors.New("legacy token revoked; remove CONVEYOR_API_TOKEN or issue a new PAT")
	}
	audit := func(credentialID string) {
		apply = append(apply, func() {
			m.recordEventLocked(SystemActor("system"), "", core.Event{Kind: "identity.legacy_token_rotated", ActorID: "system", ActorRole: core.ActorSystem, Payload: core.JSONPayload(map[string]any{"credential_id": credentialID}), At: time.Now().UTC()})
		})
	}
	switch {
	case legacy != nil && !m.userActive(legacy.UserID):
		return false, errors.New("deployment owner account is deactivated; reactivate it before startup")
	case legacy != nil && legacy.RevokedAt == nil:
		if sameHash && legacy.Kind == core.CredentialUser && legacy.Scope == core.CredentialScopeOperator {
			return false, RunIdentityTestHook(ctx, IdentityHookBootstrapBeforeCommit)
		}
		credential := *legacy
		credential.Kind, credential.Scope = core.CredentialUser, core.CredentialScopeOperator
		if !sameHash {
			credential.TokenHash, credential.LastUsedAt = hash[:], nil
		}
		apply = append(apply, func() { m.credentials[credential.ID] = credential })
		audit(credential.ID)
	default:
		ownerID := ""
		if legacy != nil {
			// A revoked marker keeps its owner: a new deployment token is
			// reissued to the same account (DEC-75(3)).
			ownerID = legacy.UserID
			retired := *legacy
			retired.Label, retired.DeploymentCredential = "retired legacy API token", false
			apply = append(apply, func() { m.credentials[retired.ID] = retired })
		} else {
			if existing, ok := m.userByEmail(identity.Email); ok && existing.Status != "active" {
				return false, errors.New("configured first operator account is deactivated")
			}
			owner, provisionErr := m.provisionUserLocked(ctx, identity.Email, identity.DisplayName, false)
			if provisionErr != nil {
				return false, fmt.Errorf("seed first operator: %w", provisionErr)
			}
			ownerID = owner.ID
			if m.orgName == "Conveyor" {
				apply = append(apply, func() { m.orgName = identity.OrganizationName })
			}
		}
		tokenID, idErr := randomIdentityID("pat", 12)
		if idErr != nil {
			return false, idErr
		}
		apply = append(apply, func() {
			m.credentials[tokenID] = identityCredential{
				ID: tokenID, UserID: ownerID, Label: "legacy API token", TokenHash: hash[:],
				Kind: core.CredentialUser, Scope: core.CredentialScopeOperator, DeploymentCredential: true, CreatedAt: time.Now().UTC(),
			}
		})
		if legacy != nil {
			audit(tokenID)
		}
	}
	if err := RunIdentityTestHook(ctx, IdentityHookBootstrapBeforeCommit); err != nil {
		return false, err
	}
	for _, write := range apply {
		write()
	}
	return true, nil
}

// deploymentOwnerLocked returns the active owner of the deployment marker.
func (m *volatileMemory) deploymentOwnerLocked() (string, bool) {
	for _, credential := range m.credentials {
		if credential.DeploymentCredential {
			return credential.UserID, m.userActive(credential.UserID)
		}
	}
	return "", false
}

// ProvisionIdentityUser implements IdentityProvisioner.
func (m *volatileMemory) ProvisionIdentityUser(ctx context.Context, email, displayName string) (core.IdentityUser, error) {
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IdentityUser{}, err
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return core.IdentityUser{}, errors.New("display name is required")
	}
	m.lock()
	defer m.unlock()
	user, err := m.provisionUserLocked(ctx, email, displayName, false)
	if err != nil {
		return core.IdentityUser{}, err
	}
	return user.IdentityUser, nil
}

// provisionUserLocked creates or resolves the account for email and redeems
// every pending invitation addressed to it. byLink selects sign-in link
// redemption, whose grants are attributed to the redeemed account.
func (m *volatileMemory) provisionUserLocked(ctx context.Context, email, displayName string, byLink bool) (identityUser, error) {
	user, ok := m.userByEmail(email)
	if !ok {
		id, err := randomIdentityID("usr", 12)
		if err != nil {
			return identityUser{}, err
		}
		user = identityUser{IdentityUser: core.IdentityUser{ID: id, Email: email, DisplayName: displayName, Status: "active", CreatedAt: time.Now().UTC()}}
		m.users[id] = user
	}
	if user.Status != "active" {
		if byLink {
			// A link to a deactivated account is refused like an unknown link.
			return identityUser{}, core.ErrInvalidCredential
		}
		return identityUser{}, errors.New("provisioned account is deactivated")
	}
	if err := m.redeemInvitationsLocked(user, byLink); err != nil {
		return identityUser{}, err
	}
	return user, nil
}

// redeemInvitationsLocked turns every invitation of the account into a role.
// This store cannot roll back, so it checks all of them before the first write:
// one that would lower a last operator refuses the whole step.
func (m *volatileMemory) redeemInvitationsLocked(user identityUser, byLink bool) error {
	var keys []memoryScopedKey
	for key := range m.invitations {
		if key.id == user.Email {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].workspace < keys[j].workspace })
	for _, key := range keys {
		if m.lowersLastOperatorLocked(key.workspace, user.ID, m.invitations[key].Role) {
			return ErrLastWorkspaceOperator
		}
	}
	for _, key := range keys {
		invitation := m.invitations[key]
		delete(m.invitations, key)
		actorID := UserActorID(invitation.InvitedBy)
		payload := map[string]any{
			"workspace_id": key.workspace, "user_id": user.ID, "email": user.Email, "role": invitation.Role,
			"invitation": false, "redemption": true, "granted_by": invitation.InvitedBy,
		}
		if byLink {
			actorID = UserActorID(user.ID)
			payload["invited_by"] = invitation.InvitedBy
		}
		actor := Actor{ID: actorID, Role: core.ActorUser}
		m.setMemberRoleLocked(key.workspace, user.ID, invitation.Role, func(event core.Event) { m.recordEventLocked(actor, key.workspace, event) })
		m.recordEventLocked(actor, key.workspace, core.Event{
			Kind: "workspace.membership_granted", ActorID: actorID, ActorRole: core.ActorUser, At: time.Now().UTC(),
			Payload: core.JSONPayload(payload),
		})
	}
	return nil
}

func (m *volatileMemory) personalTokenEventLocked(ctx context.Context, credential identityCredential, kind string) {
	actorUserID := credential.UserID
	if caller, ok := CredentialFromContext(ctx); ok {
		actorUserID = caller.OwnerUserID
	}
	m.userEventLocked(actorUserID, kind, map[string]any{"credential_id": credential.ID, "label": credential.Label})
}

// IssuePersonalAccessToken mints a human credential; the value is returned
// once and only its hash is kept.
func (m *volatileMemory) IssuePersonalAccessToken(ctx context.Context, userID, label string) (core.IssuedPersonalAccessToken, error) {
	tokenID, err := randomIdentityID("pat", 12)
	if err != nil {
		return core.IssuedPersonalAccessToken{}, err
	}
	value, hash, err := randomSecret("cv_pat_", tokenID)
	if err != nil {
		return core.IssuedPersonalAccessToken{}, err
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	user, ok := m.users[userID]
	if !ok {
		return core.IssuedPersonalAccessToken{}, fmt.Errorf("%w: identity user %s", ErrNotFound, userID)
	}
	if user.Status != "active" {
		return core.IssuedPersonalAccessToken{}, errors.New("cannot issue a token for a deactivated user")
	}
	scope := core.CredentialScopeUser
	if m.hasOperatorBinding(userID) {
		scope = core.CredentialScopeOperator
	}
	credential := identityCredential{ID: tokenID, UserID: userID, Label: strings.TrimSpace(label), TokenHash: hash, Kind: core.CredentialUser, Scope: scope, CreatedAt: time.Now().UTC()}
	m.credentials[tokenID] = credential
	m.personalTokenEventLocked(ctx, credential, "identity.personal_token_issued")
	return core.IssuedPersonalAccessToken{PersonalAccessToken: personalAccessToken(credential), Value: value}, nil
}

// AgentActorOwners implements AgentActorOwnerStore. The kind predicate keeps an
// agent:<id> actor from resolving through a person's token row, and revoked rows
// stay in scope because the acts outlive the credential.
func (m *volatileMemory) AgentActorOwners(_ context.Context, credentialIDs []string) (map[string]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	owners := make(map[string]string, len(credentialIDs))
	for _, id := range credentialIDs {
		if credential, ok := m.credentials[id]; ok && credential.Kind == retiredAgentCredentialKind {
			owners[id] = credential.UserID
		}
	}
	return owners, nil
}

// VerifyPersonalAccessToken resolves a human credential's user.
func (m *volatileMemory) VerifyPersonalAccessToken(ctx context.Context, candidate string) (core.IdentityUser, error) {
	credential, user, err := m.verifyCredential(ctx, candidate)
	if err != nil {
		return core.IdentityUser{}, err
	}
	if credential.Kind != core.CredentialUser {
		return core.IdentityUser{}, core.ErrInvalidCredential
	}
	return user, nil
}

// VerifyCredential resolves identity and scope from the stored credential
// record. The presented secret is never returned or logged.
func (m *volatileMemory) VerifyCredential(ctx context.Context, candidate string) (core.AuthenticatedCredential, error) {
	credential, _, err := m.verifyCredential(ctx, candidate)
	if err == nil && credential.Method == "" {
		credential.Method = core.CredentialMethodBearer
	}
	return credential, err
}

func (m *volatileMemory) credentialByHash(hash []byte) (identityCredential, bool) {
	for _, credential := range m.credentials {
		if subtle.ConstantTimeCompare(credential.TokenHash, hash) == 1 {
			return credential, true
		}
	}
	return identityCredential{}, false
}

// credentialUseStale reports whether a credential's last use is unset or at
// least one stamp interval before now.
func credentialUseStale(credential identityCredential, now time.Time) bool {
	return credential.LastUsedAt == nil || now.Sub(*credential.LastUsedAt) >= credentialUseGranularity
}

// verifyCredential reads under the read lock on every call, so a revocation
// or deactivation that completed first refuses this call. A stale credential
// is stamped under the write mutex only after presence, revocation, active
// owner, and staleness are rechecked against the current entry; an
// ineligible recheck refuses, and an already stamped one succeeds without a
// write (component-identity-membership).
func (m *volatileMemory) verifyCredential(ctx context.Context, candidate string) (core.AuthenticatedCredential, core.IdentityUser, error) {
	hash := sha256.Sum256([]byte(candidate))
	m.mu.RLock()
	credential, ok := m.credentialByHash(hash[:])
	user := m.users[credential.UserID]
	m.mu.RUnlock()
	// A stored agent row is refused with the same error as an unknown
	// credential, so the refusal carries no kind-specific code
	// (req-security-boundaries AC-1.3; DEC-116(3)).
	if !ok || credential.RevokedAt != nil || credential.Kind != core.CredentialUser || user.Status != "active" {
		return core.AuthenticatedCredential{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	if err := RunIdentityTestHook(ctx, IdentityHookCredentialRead); err != nil {
		return core.AuthenticatedCredential{}, core.IdentityUser{}, err
	}
	if credentialUseStale(credential, time.Now().UTC()) {
		if err := RunIdentityTestHook(ctx, IdentityHookCredentialStamping); err != nil {
			return core.AuthenticatedCredential{}, core.IdentityUser{}, err
		}
		m.lock()
		current, present := m.credentials[credential.ID]
		owner := m.users[current.UserID]
		eligible := present && current.RevokedAt == nil && current.Kind == core.CredentialUser && owner.Status == "active" && subtle.ConstantTimeCompare(current.TokenHash, hash[:]) == 1
		now := time.Now().UTC()
		stamped := eligible && credentialUseStale(current, now)
		if stamped {
			current.LastUsedAt = timePtr(now)
			m.credentials[credential.ID] = current
		}
		m.unlock()
		if !eligible {
			return core.AuthenticatedCredential{}, core.IdentityUser{}, core.ErrInvalidCredential
		}
		if stamped {
			if err := RunIdentityTestHook(ctx, IdentityHookCredentialStamped); err != nil {
				return core.AuthenticatedCredential{}, core.IdentityUser{}, err
			}
		}
		credential, user = current, owner
	}
	authenticated := core.AuthenticatedCredential{ID: credential.ID, OwnerUserID: credential.UserID, Kind: credential.Kind, Scope: credential.Scope}
	return authenticated, user.IdentityUser, nil
}

// IssueSignInLink implements InvitationSessionStore. It succeeds only for an
// existing account or a pending invitation: there is no self-registration.
func (m *volatileMemory) IssueSignInLink(ctx context.Context, email string) (core.IssuedSignInLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.IssuedSignInLink{}, err
	}
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	id, err := randomIdentityID("sil", 12)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	value, hash, err := randomSecret("cv_signin_", id)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	m.lock()
	defer m.unlock()
	user, hasUser := m.userByEmail(email)
	hasUser = hasUser && user.Status == "active"
	// One link turns every pending invitation into a role, also one to an
	// archived workspace, so the read leaves none out.
	host := &hostLinkAudit{}
	for key := range m.invitations {
		if key.id == email {
			host.invitedTo = append(host.invitedTo, key.workspace)
		}
	}
	slices.Sort(host.invitedTo)
	if !hasUser && len(host.invitedTo) == 0 {
		return core.IssuedSignInLink{}, ErrNotFound
	}
	return m.storeSignInLinkLocked(ctx, id, email, value, hash, host, nil)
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

// IssueInvitationSignInLink implements InvitationSessionStore. It issues a
// link only while workspaceID holds a pending invitation for email, and the
// resend purpose records workspace.invitation_resent in the same critical
// section. Every fallible step runs before any state changes.
func (m *volatileMemory) IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose SignInLinkPurpose) (core.IssuedSignInLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.IssuedSignInLink{}, err
	}
	if !purpose.Valid() {
		return core.IssuedSignInLink{}, errors.New("invalid sign-in link purpose")
	}
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return core.IssuedSignInLink{}, fmt.Errorf("%w: workspace membership invitation", ErrNotFound)
	}
	var resentBy string
	if purpose == SignInLinkResend {
		credential, ok := CredentialFromContext(ctx)
		if !ok || credential.OwnerUserID == "" {
			return core.IssuedSignInLink{}, errors.New("authenticated user credential is required")
		}
		resentBy = credential.OwnerUserID
	}
	id, err := randomIdentityID("sil", 12)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	value, hash, err := randomSecret("cv_signin_", id)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	m.lock()
	defer m.unlock()
	if _, ok := m.invitations[memoryScopedKey{workspace: workspaceID, id: email}]; !ok {
		return core.IssuedSignInLink{}, fmt.Errorf("%w: workspace membership invitation", ErrNotFound)
	}
	if err := RunIdentityTestHook(ctx, IdentityHookInvitationLinkLocked); err != nil {
		return core.IssuedSignInLink{}, err
	}
	if purpose == SignInLinkResend {
		if err := RunIdentityTestHook(ctx, IdentityHookInvitationResentAudit); err != nil {
			return core.IssuedSignInLink{}, err
		}
	}
	issued, err := m.storeSignInLinkLocked(ctx, id, email, value, hash, nil, nil)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	if purpose == SignInLinkResend {
		m.workspaceEventLocked(ctx, workspaceID, core.Event{
			Kind: "workspace.invitation_resent", ActorID: UserActorID(resentBy), ActorRole: core.ActorUser,
			Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": resentBy}),
		})
	}
	return issued, nil
}

// IssueMemberRecoveryLink implements InvitationSessionStore. The store lock
// covers the check, the rotation and both events.
func (m *volatileMemory) IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.IssuedSignInLink{}, err
	}
	sentBy, err := RecoveryLinkSender(ctx, workspaceID)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	id, err := randomIdentityID("sil", 12)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	value, hash, err := randomSecret("cv_signin_", id)
	if err != nil {
		return core.IssuedSignInLink{}, err
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	_, bound := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
	record, stored := m.workspaces[workspaceID]
	if !bound || !stored || record.Archived || !m.userActive(userID) {
		return core.IssuedSignInLink{}, fmt.Errorf("%w: workspace member", ErrNotFound)
	}
	email := m.users[userID].Email
	issued, err := m.storeSignInLinkLocked(ctx, id, email, value, hash, nil, func() error {
		return RunIdentityTestHook(ctx, IdentityHookRecoveryLinkAudit)
	})
	if err != nil {
		return core.IssuedSignInLink{Email: email}, err
	}
	m.workspaceEventLocked(ctx, workspaceID, core.Event{
		Kind: EventMemberRecoveryLinkSent, ActorID: UserActorID(sentBy), ActorRole: core.ActorUser,
		Payload: core.JSONPayload(MemberRecoveryLinkPayload(workspaceID, userID, sentBy)),
	})
	return issued, nil
}

// storeSignInLinkLocked rotates earlier unredeemed links for email, stores the
// new link, and records identity.signin_link_issued. The in-memory store
// commits by writing its maps, so the changed rows and a host link's resend
// events are staged, and published only after every step that can fail. ready
// is the caller's last such step. host is nil for every issuance except the
// one on the server host.
func (m *volatileMemory) storeSignInLinkLocked(ctx context.Context, id, email, value string, hash []byte, host *hostLinkAudit, ready func() error) (core.IssuedSignInLink, error) {
	now := time.Now().UTC()
	staged := map[string]signInLink{}
	for linkID, link := range m.signInLinks {
		if link.Email == email && link.RedeemedAt == nil {
			link.RedeemedAt = timePtr(now)
			staged[linkID] = link
		}
	}
	link := signInLink{ID: id, Email: email, TokenHash: hash, ExpiresAt: now.Add(signInLinkLifetime)}
	if user, ok := m.userByEmail(email); ok && user.Status == "active" {
		link.UserID = user.ID
	}
	staged[id] = link
	if err := RunIdentityTestHook(ctx, IdentityHookSignInLinkStored); err != nil {
		return core.IssuedSignInLink{}, err
	}
	payload := map[string]any{"signin_link_id": id, "email": email}
	var resends []core.Event
	if host != nil {
		if len(host.invitedTo) == 0 {
			payload["source"] = "host"
		}
		// The resend names the actor of the call and no user, because nobody
		// signs in to the server host.
		actor := ActorFromContext(ctx)
		for _, workspaceID := range host.invitedTo {
			if err := RunIdentityTestHook(ctx, IdentityHookInvitationResentAudit); err != nil {
				return core.IssuedSignInLink{}, err
			}
			resends = append(resends, core.Event{
				Kind: "workspace.invitation_resent", ActorID: actor.ID, ActorRole: actor.Role,
				Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "email": email, "resent_by": actor.ID}),
			})
		}
	}
	if ready != nil {
		if err := ready(); err != nil {
			return core.IssuedSignInLink{}, err
		}
	}
	maps.Copy(m.signInLinks, staged)
	m.deploymentEventLocked(ctx, "identity.signin_link_issued", payload)
	for i, resend := range resends {
		m.workspaceEventLocked(ctx, host.invitedTo[i], resend)
	}
	return core.IssuedSignInLink{Email: email, Value: value, ExpiresAt: link.ExpiresAt}, nil
}

// RedeemSignInLink consumes the link and creates its browser session; a
// repeated redemption finds the link already consumed.
func (m *volatileMemory) RedeemSignInLink(ctx context.Context, candidate string) (core.DashboardSession, core.IdentityUser, error) {
	hash := sha256.Sum256([]byte(candidate))
	m.takeIdentityLock(ctx)
	defer m.unlock()
	now := time.Now().UTC()
	var link signInLink
	found := false
	for _, item := range m.signInLinks {
		if subtle.ConstantTimeCompare(item.TokenHash, hash[:]) == 1 {
			link, found = item, true
			break
		}
	}
	if !found || link.RedeemedAt != nil || !link.ExpiresAt.After(now) {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	if err := RunIdentityTestHook(ctx, IdentityHookSignInRedeemLocked); err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	// This store cannot roll back, so every step that can fail comes before the
	// first write. A failed redemption then leaves the link usable.
	prepared, err := prepareDashboardSession(true)
	if err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	named := link.UserID != ""
	if !named {
		user, err := m.provisionUserLocked(ctx, link.Email, link.Email, true)
		if err != nil {
			return core.DashboardSession{}, core.IdentityUser{}, err
		}
		link.UserID = user.ID
	}
	user, ok := m.users[link.UserID]
	if !ok || user.Status != "active" {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	if named {
		// An account that was off at the grant still has invitations, and
		// this link is the act that accepts them.
		if err := m.redeemInvitationsLocked(user, true); err != nil {
			return core.DashboardSession{}, core.IdentityUser{}, err
		}
	}
	link.RedeemedAt = timePtr(now)
	m.signInLinks[link.ID] = link
	session := m.openSessionLocked(user.ID, prepared)
	m.userEventLocked(user.ID, "identity.signin_link_redeemed", map[string]any{"signin_link_id": link.ID})
	m.userEventLocked(user.ID, "identity.dashboard_session_created", map[string]any{"session_id": session.ID})
	return session, user.IdentityUser, nil
}

// SignInWithPassword never provisions an account. Unknown, deactivated, and
// passwordless accounts all take the same Argon2id path and the same error.
func (m *volatileMemory) SignInWithPassword(ctx context.Context, email, password string) (core.DashboardSession, core.IdentityUser, error) {
	normalized, normalizeErr := normalizeIdentityEmail(email)
	dummyHash := volatileDummyPasswordHash()
	encoded := dummyHash
	var candidateID string
	if normalizeErr == nil {
		if !m.mu.TryRLock() {
			noteStoreLockWait(ctx)
			m.mu.RLock()
		}
		if user, ok := m.userByEmail(normalized); ok && user.Status == "active" && user.PasswordHash != "" {
			candidateID, encoded = user.ID, user.PasswordHash
		}
		m.mu.RUnlock()
	}
	if !verifyVolatilePassword(encoded, password) || encoded == dummyHash {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	user, ok := m.users[candidateID]
	if !ok || user.Status != "active" || subtle.ConstantTimeCompare([]byte(user.PasswordHash), []byte(encoded)) != 1 {
		return core.DashboardSession{}, core.IdentityUser{}, core.ErrInvalidCredential
	}
	session, err := m.mintSessionLocked(user.ID, false)
	if err != nil {
		return core.DashboardSession{}, core.IdentityUser{}, err
	}
	m.userEventLocked(user.ID, "identity.dashboard_session_created", map[string]any{"session_id": session.ID, "method": "password"})
	return session, user.IdentityUser, nil
}

// SetOwnPassword implements InvitationSessionStore. A link-established
// session authorizes recovery; any other session must prove the current
// password when one is set.
func (m *volatileMemory) SetOwnPassword(_ context.Context, userID, sessionID, currentPassword, newPassword string) error {
	if !validVolatilePassword(newPassword) {
		return ErrInvalidPassword
	}
	encoded, err := hashVolatilePassword(newPassword)
	if err != nil {
		return err
	}
	m.lock()
	defer m.unlock()
	user, ok := m.users[userID]
	if !ok || user.Status != "active" || !m.sessionLive(sessionID, userID, time.Now().UTC()) {
		return core.ErrInvalidCredential
	}
	session := m.sessions[sessionID]
	if user.PasswordHash != "" && !session.EstablishedByLink && !verifyVolatilePassword(user.PasswordHash, currentPassword) {
		return ErrInvalidCurrentPassword
	}
	kind := "identity.password_set"
	if user.PasswordHash != "" {
		kind = "identity.password_changed"
	}
	user.PasswordHash = encoded
	m.users[userID] = user
	m.userEventLocked(userID, kind, map[string]any{"session_id": sessionID})
	return nil
}

func (m *volatileMemory) mintSessionLocked(userID string, establishedByLink bool) (core.DashboardSession, error) {
	prepared, err := prepareDashboardSession(establishedByLink)
	if err != nil {
		return core.DashboardSession{}, err
	}
	return m.openSessionLocked(userID, prepared), nil
}

// preparedSession is a session that no account holds yet, with its value.
type preparedSession struct {
	record dashboardSession
	value  string
}

// prepareDashboardSession makes the random parts of a session, which can fail,
// and stores nothing.
func prepareDashboardSession(establishedByLink bool) (preparedSession, error) {
	id, err := randomIdentityID("ses", 12)
	if err != nil {
		return preparedSession{}, err
	}
	value, hash, err := randomSecret("cv_session_", id)
	if err != nil {
		return preparedSession{}, err
	}
	now := time.Now().UTC()
	return preparedSession{value: value, record: dashboardSession{ID: id, SessionHash: hash, ExpiresAt: now.Add(dashboardSessionLifetime), LastUsedAt: now, EstablishedByLink: establishedByLink}}, nil
}

// openSessionLocked stores a prepared session for the account. It cannot fail.
func (m *volatileMemory) openSessionLocked(userID string, prepared preparedSession) core.DashboardSession {
	record := prepared.record
	record.UserID = userID
	m.sessions[record.ID] = record
	return core.DashboardSession{ID: record.ID, UserID: userID, Value: prepared.value, ExpiresAt: record.ExpiresAt}
}

// VerifyDashboardSession implements InvitationSessionStore. It reads under
// the read lock; a stale session is rechecked against the current entry under
// the write mutex, and only a call that still finds it stale extends it and
// returns the new expiry (component-identity-membership).
func (m *volatileMemory) VerifyDashboardSession(ctx context.Context, candidate string) (core.AuthenticatedCredential, error) {
	hash := sha256.Sum256([]byte(candidate))
	m.mu.RLock()
	session, operator, active := m.liveSessionLocked(hash[:], time.Now().UTC())
	m.mu.RUnlock()
	if !active {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	if err := RunIdentityTestHook(ctx, IdentityHookSessionRead); err != nil {
		return core.AuthenticatedCredential{}, err
	}
	var refreshed time.Time
	if time.Now().UTC().Sub(session.LastUsedAt) >= dashboardSessionRefreshInterval {
		if err := RunIdentityTestHook(ctx, IdentityHookSessionRefreshing); err != nil {
			return core.AuthenticatedCredential{}, err
		}
		m.mu.Lock()
		now := time.Now().UTC()
		session, operator, active = m.liveSessionLocked(hash[:], now)
		won := active && now.Sub(session.LastUsedAt) >= dashboardSessionRefreshInterval
		if won {
			session.LastUsedAt, session.ExpiresAt = now, now.Add(dashboardSessionLifetime)
			m.sessions[session.ID] = session
			refreshed = session.ExpiresAt
		}
		m.mu.Unlock()
		if !active {
			return core.AuthenticatedCredential{}, core.ErrInvalidCredential
		}
		if won {
			if err := RunIdentityTestHook(ctx, IdentityHookSessionRefreshed); err != nil {
				return core.AuthenticatedCredential{}, err
			}
		}
	}
	scope := core.CredentialScopeUser
	if operator {
		scope = core.CredentialScopeOperator
	}
	return core.AuthenticatedCredential{
		ID: session.ID, OwnerUserID: session.UserID, Kind: core.CredentialUser, Scope: scope, Method: core.CredentialMethodSession,
		SessionExpiresAt: refreshed, SessionEstablishedByLink: session.EstablishedByLink,
	}, nil
}

// liveSessionLocked finds the session with hash and reports whether it is
// unrevoked, unexpired at now, and owned by an active user, with the owner's
// live operator scope. The caller holds m.mu for reading or writing.
func (m *volatileMemory) liveSessionLocked(hash []byte, now time.Time) (dashboardSession, bool, bool) {
	for _, item := range m.sessions {
		if subtle.ConstantTimeCompare(item.SessionHash, hash) == 1 {
			active := item.RevokedAt == nil && item.ExpiresAt.After(now) && m.userActive(item.UserID)
			return item, active && m.hasOperatorBinding(item.UserID), active
		}
	}
	return dashboardSession{}, false, false
}

// RevokeDashboardSession implements InvitationSessionStore.
func (m *volatileMemory) RevokeDashboardSession(_ context.Context, userID, sessionID string) error {
	m.lock()
	defer m.unlock()
	session, ok := m.sessions[sessionID]
	if !ok || session.UserID != userID || session.RevokedAt != nil {
		return ErrNotFound
	}
	session.RevokedAt = timePtr(time.Now().UTC())
	m.sessions[sessionID] = session
	m.userEventLocked(userID, "identity.dashboard_session_revoked", map[string]any{"session_id": sessionID})
	return nil
}

// RecordInvitationDelivery implements InvitationSessionStore.
func (m *volatileMemory) RecordInvitationDelivery(ctx context.Context, email, outcome string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if outcome != "sent" && outcome != "failed" && outcome != "fallback" {
		return errors.New("invalid invitation delivery outcome")
	}
	m.lock()
	defer m.unlock()
	m.deploymentEventLocked(ctx, "identity.invitation_delivery_"+outcome, map[string]any{"email": email})
	return nil
}

// RevokePersonalAccessToken is administrative revocation by token id.
func (m *volatileMemory) RevokePersonalAccessToken(ctx context.Context, tokenID string) (core.PersonalAccessToken, error) {
	m.lock()
	defer m.unlock()
	credential, ok := m.credentials[tokenID]
	if !ok || credential.Kind != core.CredentialUser {
		return core.PersonalAccessToken{}, fmt.Errorf("%w: personal access token %s", ErrNotFound, tokenID)
	}
	return m.revokePersonalTokenLocked(ctx, credential), nil
}

func (m *volatileMemory) revokePersonalTokenLocked(ctx context.Context, credential identityCredential) core.PersonalAccessToken {
	if credential.RevokedAt == nil {
		credential.RevokedAt = timePtr(time.Now().UTC())
		m.credentials[credential.ID] = credential
	}
	m.personalTokenEventLocked(ctx, credential, "identity.personal_token_revoked")
	return personalAccessToken(credential)
}

// ListOwnPersonalAccessTokens implements PersonalAccessTokenStore; values
// are never listed, only the issuance response ever carried one.
func (m *volatileMemory) ListOwnPersonalAccessTokens(_ context.Context, userID string) ([]core.PersonalAccessToken, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	items := []core.PersonalAccessToken{}
	for _, credential := range m.credentials {
		if credential.UserID == userID && credential.Kind == core.CredentialUser {
			items = append(items, personalAccessToken(credential))
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.After(items[j].CreatedAt)
		}
		return items[i].ID < items[j].ID
	})
	return items, nil
}

// IssueOwnPersonalAccessToken implements PersonalAccessTokenStore.
func (m *volatileMemory) IssueOwnPersonalAccessToken(ctx context.Context, userID, label string) (core.IssuedPersonalAccessToken, error) {
	return m.IssuePersonalAccessToken(ctx, userID, label)
}

// RevokeOwnPersonalAccessToken implements PersonalAccessTokenStore: another
// user's token is reported exactly like a token that does not exist.
func (m *volatileMemory) RevokeOwnPersonalAccessToken(ctx context.Context, userID, tokenID string) (core.PersonalAccessToken, error) {
	m.lock()
	defer m.unlock()
	credential, ok := m.credentials[tokenID]
	if !ok || credential.UserID != userID || credential.Kind != core.CredentialUser {
		return core.PersonalAccessToken{}, fmt.Errorf("%w: personal access token %s", ErrNotFound, tokenID)
	}
	return m.revokePersonalTokenLocked(ctx, credential), nil
}

// DeactivateAccount implements IdentityProvisioner.
func (m *volatileMemory) DeactivateAccount(ctx context.Context, email string) (AccountStatusResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return AccountStatusResult{}, err
	}
	return m.setAccountStatus(ctx, email, AccountDeactivated)
}

// ReactivateAccount implements IdentityProvisioner.
func (m *volatileMemory) ReactivateAccount(ctx context.Context, email string) (AccountStatusResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return AccountStatusResult{}, err
	}
	return m.setAccountStatus(ctx, email, AccountActive)
}

func (m *volatileMemory) setAccountStatus(ctx context.Context, email, status string) (AccountStatusResult, error) {
	callerID, err := AccountStatusCaller(ctx, status)
	if err != nil {
		return AccountStatusResult{}, err
	}
	if email, err = normalizeIdentityEmail(email); err != nil {
		return AccountStatusResult{}, err
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	if err := RunIdentityTestHook(ctx, IdentityHookAccountStatusLocked); err != nil {
		return AccountStatusResult{}, err
	}
	ownerID, ownerActive := m.deploymentOwnerLocked()
	if callerID != "" && (!ownerActive || ownerID != callerID) {
		return AccountStatusResult{}, ErrInstanceAdministrationRequired
	}
	user, ok := m.userByEmail(email)
	if !ok {
		return AccountStatusResult{}, fmt.Errorf("%w: account", ErrNotFound)
	}
	if status == AccountDeactivated && ownerActive && ownerID == user.ID {
		return AccountStatusResult{}, ErrInstanceAdministratorProtected
	}
	if user.Status != status {
		// The in-memory store commits by writing its maps, so the status is
		// published only after the last step that can fail.
		user.Status = status
		if err := RunIdentityTestHook(ctx, IdentityHookAccountStatusAudit); err != nil {
			return AccountStatusResult{}, err
		}
		m.users[user.ID] = user
		if status == AccountDeactivated {
			m.revokeIssuerWorkOrderTokensLocked(user.ID, time.Now().UTC())
		}
		kind, payload := AccountStatusEvent(status, user.ID, user.Email)
		m.deploymentEventLocked(ctx, kind, payload)
	}
	if status == AccountActive {
		return NewAccountStatusResult(status, nil), nil
	}
	return NewAccountStatusResult(status, m.accountVacanciesLocked(user.ID, callerID)), nil
}

// accountVacanciesLocked returns each live workspace that targetID operates
// and that has no active operator. Nobody can work in an archived workspace, so
// it is neither named nor counted.
func (m *volatileMemory) accountVacanciesLocked(targetID, callerID string) []AccountVacancy {
	staffed := map[string]bool{}
	for key, binding := range m.memberships {
		if binding.Role == core.WorkspaceRoleOperator && m.userActive(key.id) {
			staffed[key.workspace] = true
		}
	}
	var vacancies []AccountVacancy
	for key, binding := range m.memberships {
		if key.id != targetID || binding.Role != core.WorkspaceRoleOperator || staffed[key.workspace] || m.archivedLocked(key.workspace) {
			continue
		}
		_, visible := m.memberships[memoryScopedKey{workspace: key.workspace, id: callerID}]
		vacancies = append(vacancies, AccountVacancy{WorkspaceID: key.workspace, Visible: visible})
	}
	return vacancies
}

// takeIdentityLock takes the store lock for an identity write that must not
// overlap an account status act. The hook runs only when the lock is taken, so
// a test sees the write wait instead of guessing that it does.
func (m *volatileMemory) takeIdentityLock(ctx context.Context) {
	if m.mu.TryLock() {
		return
	}
	noteStoreLockWait(ctx)
	m.mu.Lock()
}

// noteStoreLockWait tells a test that a call is about to wait for the store
// lock. The call goes on in any case, so the hook's error has no meaning here.
func noteStoreLockWait(ctx context.Context) {
	_ = RunIdentityTestHook(ctx, IdentityHookStoreLockWaiting)
}

// DeactivateIdentityUser closes the account.
func (m *volatileMemory) DeactivateIdentityUser(ctx context.Context, userID string) (core.IdentityUser, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.IdentityUser{}, err
	}
	m.lock()
	defer m.unlock()
	user, ok := m.users[userID]
	if !ok {
		return core.IdentityUser{}, fmt.Errorf("%w: identity user %s", ErrNotFound, userID)
	}
	user.Status = "deactivated"
	m.users[userID] = user
	return user.IdentityUser, nil
}

func personalAccessToken(credential identityCredential) core.PersonalAccessToken {
	return core.PersonalAccessToken{
		ID: credential.ID, UserID: credential.UserID, Label: credential.Label, DeploymentCredential: credential.DeploymentCredential,
		LastUsedAt: credential.LastUsedAt, RevokedAt: credential.RevokedAt, CreatedAt: credential.CreatedAt,
	}
}

// AuthorizeInstanceAdministration implements MembershipStore: only the active
// owner of the deployment marker is the instance-administration principal
// (DEC-75(1)).
func (m *volatileMemory) AuthorizeInstanceAdministration(_ context.Context, userID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	owner, active := m.deploymentOwnerLocked()
	return active && userID != "" && owner == userID, nil
}

// AuthorizeDeployment implements MembershipStore: deployment authority is
// the operator bundle, held by any active user with a live operator binding.
func (m *volatileMemory) AuthorizeDeployment(_ context.Context, userID string, capability core.Capability) (bool, error) {
	if !core.RoleAllows(core.WorkspaceRoleOperator, capability) {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.userActive(userID) && m.hasOperatorBinding(userID), nil
}

// AuthorizeWorkspace implements MembershipStore.
func (m *volatileMemory) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	role, bound, err := MemoizeWorkspaceRole(ctx, userID, workspaceID, m.loadWorkspaceRole(userID, workspaceID))
	if err != nil {
		return false, err
	}
	return bound && core.RoleAllows(role, capability), nil
}

func (m *volatileMemory) AuthorizeWorkspaceUsers(_ context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]bool, len(userIDs))
	for _, userID := range userIDs {
		binding, ok := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
		out[userID] = ok && !m.archivedLocked(workspaceID) && core.RoleAllows(binding.Role, capability)
	}
	return out, nil
}

// AuthorizeWorkspaceCapabilities implements MembershipStore.
func (m *volatileMemory) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	if len(capabilities) == 0 {
		return map[core.Capability]bool{}, nil
	}
	role, bound, err := MemoizeWorkspaceRole(ctx, userID, workspaceID, m.loadWorkspaceRole(userID, workspaceID))
	if err != nil {
		return nil, err
	}
	out := make(map[core.Capability]bool, len(capabilities))
	for _, capability := range capabilities {
		out[capability] = bound && core.RoleAllows(role, capability)
	}
	return out, nil
}

func (m *volatileMemory) loadWorkspaceRole(userID, workspaceID string) func() (core.WorkspaceRole, bool, error) {
	return func() (core.WorkspaceRole, bool, error) {
		m.mu.RLock()
		defer m.mu.RUnlock()
		binding, ok := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
		if !ok || m.archivedLocked(workspaceID) {
			return "", false, nil
		}
		return binding.Role, true, nil
	}
}

// ListWorkspacesForUser implements MembershipStore.
func (m *volatileMemory) ListWorkspacesForUser(_ context.Context, userID string) ([]core.Workspace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []core.Workspace
	for key := range m.memberships {
		if key.id != userID {
			continue
		}
		if record, ok := m.workspaces[key.workspace]; ok && !record.Archived {
			result = append(result, record.Workspace)
		}
	}
	sortWorkspaces(result)
	return result, nil
}

func sortWorkspaces(items []core.Workspace) {
	sort.Slice(items, func(i, j int) bool {
		if a, b := strings.ToLower(items[i].Name), strings.ToLower(items[j].Name); a != b {
			return a < b
		}
		return items[i].ID < items[j].ID
	})
}

// ListWorkspaceMembers implements MembershipStore.
func (m *volatileMemory) ListWorkspaceMembers(ctx context.Context, requesterUserID, workspaceID string) ([]core.WorkspaceMembership, error) {
	allowed, err := m.AuthorizeWorkspace(ctx, requesterUserID, workspaceID, core.CapabilityViewWorkspace)
	if err != nil || !allowed {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []core.WorkspaceMembership
	for key, binding := range m.memberships {
		if key.workspace != workspaceID {
			continue
		}
		user := m.users[key.id]
		result = append(result, core.WorkspaceMembership{WorkspaceID: workspaceID, UserID: key.id, Email: user.Email, DisplayName: user.DisplayName, Role: binding.Role, CreatedAt: binding.CreatedAt})
	}
	sort.Slice(result, func(i, j int) bool {
		if a, b := strings.ToLower(result[i].DisplayName), strings.ToLower(result[j].DisplayName); a != b {
			return a < b
		}
		return result[i].UserID < result[j].UserID
	})
	return result, nil
}

// ListWorkspaceInvitations implements MembershipStore; every stored
// invitation is pending, redemption and revocation both remove it.
func (m *volatileMemory) ListWorkspaceInvitations(_ context.Context, workspaceID string) ([]core.WorkspaceInvitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []core.WorkspaceInvitation
	for key, invitation := range m.invitations {
		if key.workspace != workspaceID {
			continue
		}
		result = append(result, core.WorkspaceInvitation{
			WorkspaceID: workspaceID, Email: key.id, Role: invitation.Role, InvitedBy: invitation.InvitedBy,
			InvitedByDisplayName: m.users[invitation.InvitedBy].DisplayName, CreatedAt: invitation.CreatedAt,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].CreatedAt.Equal(result[j].CreatedAt) {
			return result[i].CreatedAt.After(result[j].CreatedAt)
		}
		return result[i].Email < result[j].Email
	})
	return result, nil
}

// GrantWorkspaceRole implements MembershipStore. An address without an
// account gets a pending invitation; an account gets the binding now.
func (m *volatileMemory) GrantWorkspaceRole(ctx context.Context, email, workspaceID string, role core.WorkspaceRole) (core.MembershipGrant, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.MembershipGrant{}, &GrantInputError{Field: GrantInputActor, cause: err}
	}
	email, credential, err := ValidateGrantInput(ctx, email, role)
	if err != nil {
		return core.MembershipGrant{}, err
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	// An archived workspace refuses a role change as a missing one does, so a
	// change that lost the race with an archive cannot alter who can restore it.
	if record, ok := m.workspaces[workspaceID]; !ok || record.Archived {
		return core.MembershipGrant{}, fmt.Errorf("%w: workspace membership", ErrNotFound)
	}
	now := time.Now().UTC()
	user, hasUser := m.userByEmail(email)
	invitation := !hasUser || user.Status != "active"
	if invitation {
		m.invitations[memoryScopedKey{workspace: workspaceID, id: email}] = workspaceInvitation{Role: role, InvitedBy: credential.OwnerUserID, CreatedAt: now}
	} else {
		if m.lowersLastOperatorLocked(workspaceID, user.ID, role) {
			return core.MembershipGrant{}, ErrLastWorkspaceOperator
		}
		m.setMemberRoleLocked(workspaceID, user.ID, role, func(event core.Event) { m.appendEventLocked(ctx, event) })
		delete(m.invitations, memoryScopedKey{workspace: workspaceID, id: email})
	}
	m.workspaceEventLocked(ctx, workspaceID, core.Event{Kind: "workspace.membership_granted", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspaceID, "email": email, "role": role, "invitation": invitation, "granted_by": credential.OwnerUserID,
	})})
	return core.MembershipGrant{Email: email, Role: role, Invitation: invitation}, nil
}

// lowersLastOperatorLocked reports whether the role would leave the workspace
// with no operator role.
func (m *volatileMemory) lowersLastOperatorLocked(workspaceID, userID string, role core.WorkspaceRole) bool {
	previous := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
	return previous.Role == core.WorkspaceRoleOperator && role != core.WorkspaceRoleOperator && m.operatorCount(workspaceID) <= 1
}

// setMemberRoleLocked gives the account the role in place of any role it has,
// and clears the assignments of a member who can no longer claim work. The
// caller has refused a change that lowersLastOperatorLocked reports. record
// writes each event under the caller's actor.
func (m *volatileMemory) setMemberRoleLocked(workspaceID, userID string, role core.WorkspaceRole, record func(core.Event)) {
	key := memoryScopedKey{workspace: workspaceID, id: userID}
	previous, bound := m.memberships[key]
	binding := workspaceBinding{Role: role, CreatedAt: time.Now().UTC()}
	if bound {
		binding.CreatedAt = previous.CreatedAt
	}
	m.memberships[key] = binding
	if bound && core.RoleAllows(previous.Role, core.CapabilityClaimWork) && !core.RoleAllows(role, core.CapabilityClaimWork) {
		m.clearMemberAssignmentsLocked(workspaceID, userID, record)
	}
}

// RevokeWorkspaceInvitation implements MembershipStore.
func (m *volatileMemory) RevokeWorkspaceInvitation(ctx context.Context, email, workspaceID string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return err
	}
	credential, ok := CredentialFromContext(ctx)
	if !ok {
		return errors.New("authenticated user credential is required")
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	if err := RunIdentityTestHook(ctx, IdentityHookInvitationRevokeLocked); err != nil {
		return err
	}
	key := memoryScopedKey{workspace: workspaceID, id: email}
	if _, ok := m.invitations[key]; !ok {
		return fmt.Errorf("%w: workspace membership invitation", ErrNotFound)
	}
	delete(m.invitations, key)
	// The person's link must stop working with the invitation, and a link does
	// not record which invitation or act issued it. So every unused link of the
	// address ends, also one that names an account. Another workspace that still
	// invites the address can send a fresh link.
	now := time.Now().UTC()
	for linkID, link := range m.signInLinks {
		if link.Email == email && link.RedeemedAt == nil {
			link.RedeemedAt = timePtr(now)
			m.signInLinks[linkID] = link
		}
	}
	m.workspaceEventLocked(ctx, workspaceID, core.Event{Kind: "workspace.membership_revoked", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspaceID, "email": email, "invitation": true, "revoked_by": credential.OwnerUserID,
	})})
	return nil
}

// RevokeWorkspaceRole implements MembershipStore; the last operator of a
// workspace cannot be removed.
func (m *volatileMemory) RevokeWorkspaceRole(ctx context.Context, userID, workspaceID string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.takeIdentityLock(ctx)
	defer m.unlock()
	if record, ok := m.workspaces[workspaceID]; !ok || record.Archived {
		return fmt.Errorf("%w: workspace membership", ErrNotFound)
	}
	key := memoryScopedKey{workspace: workspaceID, id: userID}
	binding, ok := m.memberships[key]
	if !ok {
		return fmt.Errorf("%w: workspace membership", ErrNotFound)
	}
	if binding.Role == core.WorkspaceRoleOperator && m.operatorCount(workspaceID) <= 1 {
		return ErrLastWorkspaceOperator
	}
	delete(m.memberships, key)
	m.clearMemberAssignmentsLocked(workspaceID, userID, func(event core.Event) { m.appendEventLocked(ctx, event) })
	m.workspaceEventLocked(ctx, workspaceID, core.Event{Kind: "workspace.membership_revoked", Payload: core.JSONPayload(map[string]any{
		"workspace_id": workspaceID, "user_id": userID,
	})})
	return nil
}

func (m *volatileMemory) clearMemberAssignmentsLocked(workspaceID, userID string, record func(core.Event)) {
	var ids []string
	for id, task := range m.tasks {
		if task.Workspace == workspaceID && task.Assignee != nil && task.Assignee.UserID == userID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		task := m.tasks[id]
		task.Assignee = nil
		m.tasks[id] = task
		record(core.Event{TaskID: id, Kind: "task.assignee.cleared", Payload: core.JSONPayload(map[string]any{
			"assignee_user_id": "", "revoked_user_id": userID,
		})})
	}
}

// ConfigureGitHubAppKeyEncryptionKey installs the process-only AES-256 key
// that seals workspace GitHub App private keys. The key is never returned by
// metadata reads.
func (m *volatileMemory) ConfigureGitHubAppKeyEncryptionKey(key []byte) {
	m.mu.Lock()
	defer m.unlock()
	m.gitHubAppEncryptionKey = append([]byte(nil), key...)
}

func (m *volatileMemory) gitHubAppKeyAEAD() (cipher.AEAD, error) {
	if len(m.gitHubAppEncryptionKey) != 32 {
		return nil, ErrGitHubAppKey
	}
	block, err := aes.NewCipher(m.gitHubAppEncryptionKey)
	if err != nil {
		return nil, ErrGitHubAppKey
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrGitHubAppKey
	}
	return aead, nil
}

func (m *volatileMemory) sealGitHubAppKey(owner, privateKey, appSlug string) (gitHubAppKeyRecord, error) {
	aead, err := m.gitHubAppKeyAEAD()
	if err != nil {
		return gitHubAppKeyRecord{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return gitHubAppKeyRecord{}, fmt.Errorf("generate GitHub App key nonce: %w", err)
	}
	return gitHubAppKeyRecord{Owner: owner, Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, []byte(privateKey), []byte(owner)), AppSlug: appSlug, StoredAt: time.Now().UTC()}, nil
}

func (m *volatileMemory) openGitHubAppKey(record gitHubAppKeyRecord) (string, error) {
	aead, err := m.gitHubAppKeyAEAD()
	if err != nil {
		return "", err
	}
	if len(record.Nonce) != aead.NonceSize() {
		return "", ErrGitHubAppKeyDecrypt
	}
	plaintext, err := aead.Open(nil, record.Nonce, record.Ciphertext, []byte(record.Owner))
	if err != nil {
		return "", ErrGitHubAppKeyDecrypt
	}
	return string(plaintext), nil
}

func (m *volatileMemory) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	values := make([]string, 0, len(m.workspaceGitHubApps))
	for _, app := range m.workspaceGitHubApps {
		value, err := m.openGitHubAppKey(app.sealed)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}

	sort.Strings(values)
	return values, nil
}
