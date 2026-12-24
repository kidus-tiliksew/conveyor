package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// IdentityProvisioner is the deployment-administration account boundary.
// It must only be mounted behind the instance-administration principal's own
// user credential; workspace capabilities do not authorize account creation
// (REQ-1/AC-1.2-AC-1.3; DEC-75(2)).
type IdentityProvisioner interface {
	ProvisionIdentityUser(context.Context, string, string) (core.IdentityUser, error)
	// DeactivateAccount turns the account of an email address off, and
	// ReactivateAccount turns it back on. Each changes the account's status
	// and nothing else, so roles, invitations, credentials, sessions and task
	// assignments wait unchanged. A real change records one deployment event
	// in the same transaction. A repeat writes nothing and answers the same
	// result. Both check again, under the locks that order them, that the
	// caller still holds instance administration. ReactivateAccount also
	// accepts the server host's own command, HostAccountActor with no
	// credential.
	DeactivateAccount(ctx context.Context, email string) (AccountStatusResult, error)
	ReactivateAccount(ctx context.Context, email string) (AccountStatusResult, error)
}

// The two values of an account's status.
const (
	AccountActive      = "active"
	AccountDeactivated = "deactivated"
)

// The deployment events of the two account status acts.
const (
	EventAccountDeactivated = "identity.account_deactivated"
	EventAccountReactivated = "identity.account_reactivated"
)

// AccountStatusResult answers an account status act. After a deactivation
// WorkspacesWithoutActiveOperator names, in order, each workspace the account
// operates that has no active operator, but only where the caller holds a role.
// OtherWorkspacesWithoutActiveOperator counts the rest, because a person must
// not learn the ID of a workspace they cannot see. An archived workspace is in
// neither. A reactivation answers an empty list and 0.
type AccountStatusResult struct {
	Status                               string   `json:"status"`
	WorkspacesWithoutActiveOperator      []string `json:"workspaces_without_active_operator"`
	OtherWorkspacesWithoutActiveOperator int      `json:"other_workspaces_without_active_operator"`
}

// AccountVacancy is one workspace that a deactivated account leaves without an
// active operator. Visible reports whether the caller holds a role there.
type AccountVacancy struct {
	WorkspaceID string
	Visible     bool
}

// NewAccountStatusResult builds the answer from the vacancies a store read.
func NewAccountStatusResult(status string, vacancies []AccountVacancy) AccountStatusResult {
	result := AccountStatusResult{Status: status, WorkspacesWithoutActiveOperator: []string{}}
	for _, vacancy := range vacancies {
		if vacancy.Visible {
			result.WorkspacesWithoutActiveOperator = append(result.WorkspacesWithoutActiveOperator, vacancy.WorkspaceID)
		} else {
			result.OtherWorkspacesWithoutActiveOperator++
		}
	}
	slices.Sort(result.WorkspacesWithoutActiveOperator)
	return result
}

// AccountStatusEvent returns the kind and the payload of the event that a
// change to status records.
func AccountStatusEvent(status, userID, email string) (string, map[string]any) {
	kind := EventAccountReactivated
	if status == AccountDeactivated {
		kind = EventAccountDeactivated
	}
	return kind, map[string]any{"user_id": userID, "email": email}
}

var (
	// ErrInstanceAdministrationRequired refuses an account status act whose
	// caller does not hold instance administration. It is not ErrNotFound, so
	// a caller that lost the authority never learns whether the account exists.
	ErrInstanceAdministrationRequired = errors.New("instance administration is required")
	// ErrInstanceAdministratorProtected refuses to deactivate the account that
	// holds instance administration, because nobody could turn it back on
	// through the API.
	ErrInstanceAdministratorProtected = errors.New("the account that holds instance administration cannot be deactivated")
)

// HostAccountActor is the actor of an account act that a person runs on the
// server host, where access to the database is the authority.
func HostAccountActor() Actor { return SystemActor("conveyor-cli") }

// AccountStatusCaller returns the user ID whose instance administration a
// change to status needs. The ID is empty for the host command, which may only
// reactivate. Any other caller must be the person that its own credential
// names, so a payload or a mismatched actor never lends authority.
func AccountStatusCaller(ctx context.Context, status string) (string, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	credential, ok := CredentialFromContext(ctx)
	if !ok {
		if status == AccountActive && actor == HostAccountActor() {
			return "", nil
		}
		return "", ErrInstanceAdministrationRequired
	}
	if credential.Kind != core.CredentialUser || credential.OwnerUserID == "" ||
		actor != (Actor{ID: UserActorID(credential.OwnerUserID), Role: core.ActorUser}) {
		return "", ErrInstanceAdministrationRequired
	}
	return credential.OwnerUserID, nil
}

// CallerIdentityStore reads only the authenticated caller. The caller user ID
// comes from credential context; workspaceID is empty unless an authorized
// optional workspace context was supplied (REQ-2/AC-2.1, REQ-3/AC-3.1).
type CallerIdentityStore interface {
	GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error)
}

// OwnProfileStore mutates only the authenticated dashboard-session owner. Both
// identifiers come from the verified cookie, so another user's profile cannot
// be addressed through this boundary (REQ-10/AC-10.8).
type OwnProfileStore interface {
	SetOwnDisplayName(context.Context, string, string, string) (core.CallerIdentity, error)
}

// MembershipStore is the only workspace authorization boundary. Callers name
// capabilities and never inspect persisted roles directly (REQ-8/AC-8.1).
//
// AuthorizeInstanceAdministration answers whether the active user owns the
// sole deployment_credential marker. It is independent of every role,
// binding, workspace selection, and credential scope, and it is the only
// authority for provisioning accounts and resolving the account directory
// (req-accounts-and-membership AC-1.3, AC-4.3; DEC-75(1), DEC-75(2)).
//
// Workspace creation admits that owner or a workspace creator, an active
// account with an operator binding in at least one workspace. The HTTP
// policy composes the two existing checks: AuthorizeInstanceAdministration
// first, then AuthorizeDeployment with manage_workspace only after the owner
// check refuses (AC-1.4; DEC-75(2)). No persisted right, role, or capability
// represents creation.
type MembershipStore interface {
	AuthorizeDeployment(context.Context, string, core.Capability) (bool, error)
	AuthorizeInstanceAdministration(context.Context, string) (bool, error)
	AuthorizeWorkspace(context.Context, string, string, core.Capability) (bool, error)
	AuthorizeWorkspaceUsers(context.Context, []string, string, core.Capability) (map[string]bool, error)
	// AuthorizeWorkspaceCapabilities answers several capabilities with one
	// binding read: an entry per requested capability, each equal to
	// AuthorizeWorkspace's answer; a missing binding grants nothing and a read
	// error returns no decisions (component-identity-membership, Capability
	// batches).
	AuthorizeWorkspaceCapabilities(context.Context, string, string, []core.Capability) (map[core.Capability]bool, error)
	ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error)
	ListWorkspaceMembers(context.Context, string, string) ([]core.WorkspaceMembership, error)
	ListWorkspaceInvitations(context.Context, string) ([]core.WorkspaceInvitation, error)
	GrantWorkspaceRole(context.Context, string, string, core.WorkspaceRole) (core.MembershipGrant, error)
	RevokeWorkspaceInvitation(context.Context, string, string) error
	RevokeWorkspaceRole(context.Context, string, string) error
}

// InvitationSessionStore owns the opaque, hashed browser bootstrap
// credentials. Issuance is restricted to an existing invitation or account;
// there is deliberately no registration operation.
//
// IssueSignInLink admits any active account or any pending invitation and
// serves only the host-local `conveyor user issue-link` act
// (req-invitations-and-sign-in REQ-3). The HTTP membership routes call
// IssueInvitationSignInLink, which requires a pending invitation for exactly
// the named workspace and email under the same email serialization that
// rotates and stores the link (req-accounts-and-membership AC-2.1, AC-4.3;
// component-identity-membership).
//
// IssueMemberRecoveryLink issues a link for an active account that holds a
// role in the named workspace, which must also be the bound workspace, and
// records who sent it in the same transaction. Every other user ID answers
// ErrNotFound with an empty result, so a caller cannot learn that the account
// exists elsewhere. When a later step fails, the result still names the
// member's stored email and never the link, so the caller can record the
// failed delivery.
type InvitationSessionStore interface {
	IssueSignInLink(context.Context, string) (core.IssuedSignInLink, error)
	IssueInvitationSignInLink(ctx context.Context, workspaceID, email string, purpose SignInLinkPurpose) (core.IssuedSignInLink, error)
	IssueMemberRecoveryLink(ctx context.Context, workspaceID, userID string) (core.IssuedSignInLink, error)
	RedeemSignInLink(context.Context, string) (core.DashboardSession, core.IdentityUser, error)
	SignInWithPassword(context.Context, string, string) (core.DashboardSession, core.IdentityUser, error)
	SetOwnPassword(context.Context, string, string, string, string) error
	// VerifyDashboardSession checks the session, its active owner, and live
	// operator scope on every call, and refreshes the stored expiry at most
	// once per five-minute refresh interval. SessionExpiresAt is the
	// refresh output: the exact persisted new expiry only when this call's
	// refresh won, and zero otherwise. Zero never means expiry or failure
	// (component-identity-membership).
	VerifyDashboardSession(context.Context, string) (core.AuthenticatedCredential, error)
	RevokeDashboardSession(context.Context, string, string) error
	RecordInvitationDelivery(context.Context, string, string) error
}

// SignInLinkPurpose is selected by the server, never by request input. The
// resend purpose appends workspace.invitation_resent in the issuance
// transaction; the invitation purpose follows a grant and appends no resend.
type SignInLinkPurpose string

const (
	SignInLinkInvitation SignInLinkPurpose = "invitation"
	SignInLinkResend     SignInLinkPurpose = "resend"
)

// Valid reports whether purpose is one of the two server-selected purposes.
func (p SignInLinkPurpose) Valid() bool {
	return p == SignInLinkInvitation || p == SignInLinkResend
}

// StorableID reports whether a database can hold id as text. A database fails
// on a zero byte or invalid UTF-8, and an ID that nobody can have must read as
// not found instead.
func StorableID(id string) bool {
	return utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

// EventMemberRecoveryLinkSent records that an operator had a recovery link
// issued for a member. It says nothing about the email, whose outcome is a
// deployment event of its own.
const EventMemberRecoveryLinkSent = "workspace.member_recovery_link_sent"

// RecoveryLinkSender returns the user ID of the person who sends a recovery
// link in workspaceID. The link lets its holder sign in as the member, so the
// sender must be the person that the request's own credential names, acting in
// the workspace that the request was authorized for.
func RecoveryLinkSender(ctx context.Context, workspaceID string) (string, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	if bound, ok := WorkspaceFromContext(ctx); !ok || bound != workspaceID {
		return "", errors.New("a recovery link must be sent in the bound workspace")
	}
	credential, ok := CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser || credential.OwnerUserID == "" ||
		actor != (Actor{ID: UserActorID(credential.OwnerUserID), Role: core.ActorUser}) {
		return "", errors.New("authenticated user credential is required")
	}
	return credential.OwnerUserID, nil
}

// MemberRecoveryLinkPayload is the payload of the event of one recovery link.
// It names the workspace, the member and the sender, and never the link.
func MemberRecoveryLinkPayload(workspaceID, userID, sentBy string) map[string]any {
	return map[string]any{"workspace_id": workspaceID, "user_id": userID, "sent_by": sentBy}
}

// Identity test-hook stages. Each backend calls the context hook at these
// points while holding its email serialization, so shared and native tests
// can hold one side of a race with channels or inject a failure at the resend
// audit append (component-identity-membership, Verification).
const (
	IdentityHookInvitationLinkLocked   = "invitation_link_locked"
	IdentityHookInvitationResentAudit  = "invitation_resent_audit"
	IdentityHookInvitationRevokeLocked = "invitation_revoke_locked"
	IdentityHookSignInRedeemLocked     = "signin_redeem_locked"
	// IdentityHookSignInLinkStored runs right after a new link's row was
	// written, or staged in the in-memory store, and before anything commits.
	IdentityHookSignInLinkStored = "signin_link_stored"
	// IdentityHookRecoveryLinkAudit runs after a recovery link was stored and
	// before its workspace event is appended.
	IdentityHookRecoveryLinkAudit = "recovery_link_audit"
	// IdentityHookBootstrapLocked runs after BootstrapIdentity holds its
	// serialization and before it reads the deployment marker.
	IdentityHookBootstrapLocked = "bootstrap_locked"
	// IdentityHookBootstrapBeforeCommit runs after every BootstrapIdentity
	// write, including rotation and its audit, and before the commit.
	IdentityHookBootstrapBeforeCommit = "bootstrap_before_commit"
	// IdentityHookSessionRead runs after VerifyDashboardSession's initial
	// read found a live session and before any refresh decision, with no
	// transaction, row lock, or mutex held.
	IdentityHookSessionRead = "session_read"
	// IdentityHookSessionRefreshing runs immediately before each conditional
	// dashboard-session refresh attempt.
	IdentityHookSessionRefreshing = "session_refreshing"
	// IdentityHookSessionRefreshed runs only after a refresh changed the
	// session row, so exactly the winning verification reaches it.
	IdentityHookSessionRefreshed = "session_refreshed"
	// IdentityHookCredentialRead runs after bearer verification's initial
	// read found a live credential and before any use-stamp decision, with
	// no transaction, row lock, or mutex held.
	IdentityHookCredentialRead = "credential_read"
	// IdentityHookCredentialStamping runs immediately before each
	// conditional last_used_at stamp attempt.
	IdentityHookCredentialStamping = "credential_stamping"
	// IdentityHookCredentialStamped runs only after a stamp changed the
	// credential row, so exactly the winning verification reaches it.
	IdentityHookCredentialStamped = "credential_stamped"
	// IdentityHookAccountStatusLocked runs after an account status act holds
	// its locks and before it decides from the account's status.
	IdentityHookAccountStatusLocked = "account_status_locked"
	// IdentityHookAccountStatusAudit runs after an account status act staged
	// the new status and before it appends the event.
	IdentityHookAccountStatusAudit = "account_status_audit"
	// IdentityHookStoreLockWaiting runs in the in-memory store when an
	// identity write finds the store lock taken, before the write waits for
	// it. The database stores report such a wait themselves.
	IdentityHookStoreLockWaiting = "store_lock_waiting"
)

type identityTestHookKey struct{}

// WithIdentityTestHook attaches a test-only hook that identity stores call at
// the named stages. A non-nil error aborts the surrounding transaction. No
// production caller sets it.
func WithIdentityTestHook(ctx context.Context, hook func(stage string) error) context.Context {
	return context.WithValue(ctx, identityTestHookKey{}, hook)
}

// RunIdentityTestHook calls the context's identity test hook for stage, if
// any, and returns its error.
func RunIdentityTestHook(ctx context.Context, stage string) error {
	hook, _ := ctx.Value(identityTestHookKey{}).(func(string) error)
	if hook == nil {
		return nil
	}
	return hook(stage)
}

type workspaceRoleMemoKey struct{}

type workspaceRoleID struct {
	userID, workspaceID string
}

type workspaceRoleBinding struct {
	role  core.WorkspaceRole
	bound bool
	err   error
}

type workspaceRoleMemo struct {
	mu     sync.Mutex
	loaded map[workspaceRoleID]workspaceRoleBinding
}

// WithWorkspaceRoleMemo attaches a request-scoped workspace role memo. Later
// AuthorizeWorkspace and AuthorizeWorkspaceCapabilities calls for the same
// user and workspace reuse the binding and run no query. The memo dies with
// the request.
func WithWorkspaceRoleMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(workspaceRoleMemoKey{}).(*workspaceRoleMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, workspaceRoleMemoKey{}, &workspaceRoleMemo{loaded: make(map[workspaceRoleID]workspaceRoleBinding)})
}

// MemoizeWorkspaceRole returns the workspace role for userID in workspaceID.
// With a memo on ctx, load runs at most once per pair; without one, every
// call loads.
func MemoizeWorkspaceRole(ctx context.Context, userID, workspaceID string, load func() (core.WorkspaceRole, bool, error)) (core.WorkspaceRole, bool, error) {
	memo, _ := ctx.Value(workspaceRoleMemoKey{}).(*workspaceRoleMemo)
	if memo == nil {
		return load()
	}
	id := workspaceRoleID{userID: userID, workspaceID: workspaceID}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if got, ok := memo.loaded[id]; ok {
		return got.role, got.bound, got.err
	}
	role, bound, err := load()
	memo.loaded[id] = workspaceRoleBinding{role: role, bound: bound, err: err}
	return role, bound, err
}

var (
	ErrInvalidCurrentPassword = errors.New("invalid current password")
	ErrInvalidPassword        = errors.New("password must contain between 12 and 1024 bytes")
	ErrGitHubAppKey           = errors.New("GitHub App key encryption key unavailable")
	ErrGitHubAppKeyDecrypt    = errors.New("GitHub App key decryption failed")
)

// PersonalAccessTokenStore is the self-service human-credential boundary. Every
// method takes the owning user resolved from the presented credential, so a
// caller cannot name another user's tokens: cross-user reads and revocations
// are unrepresentable here rather than merely rejected (REQ-2/AC-2.1).
// Administrative revocation by token ID alone stays outside this interface.
type PersonalAccessTokenStore interface {
	ListOwnPersonalAccessTokens(context.Context, string) ([]core.PersonalAccessToken, error)
	IssueOwnPersonalAccessToken(context.Context, string, string) (core.IssuedPersonalAccessToken, error)
	RevokeOwnPersonalAccessToken(context.Context, string, string) (core.PersonalAccessToken, error)
}

// AgentActorOwnerStore resolves the acts recorded under a retired agent
// credential to the user who owns it. The read covers every stored agent row,
// revoked ones included, because the acts outlive the credential. An ID naming
// no stored agent row has no entry: the read never fails on it and never invents
// an owner (req-security-boundaries AC-1.3; DEC-116(3);
// component-identity-membership invariant 35).
type AgentActorOwnerStore interface {
	AgentActorOwners(ctx context.Context, credentialIDs []string) (map[string]string, error)
}
