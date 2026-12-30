package core

import (
	"sort"
	"time"
)

// WorkspaceRole is a persisted membership label. Authorization call sites use
// Capability instead, so changing a bundle never requires editing enforcement.
type WorkspaceRole string

const (
	WorkspaceRoleViewer      WorkspaceRole = "viewer"
	WorkspaceRoleExecutor    WorkspaceRole = "executor"
	WorkspaceRoleContributor WorkspaceRole = "contributor"
	WorkspaceRoleMaintainer  WorkspaceRole = "maintainer"
	WorkspaceRoleOperator    WorkspaceRole = "operator"
)

type Capability string

const (
	CapabilityViewWorkspace    Capability = "view_workspace"
	CapabilityClaimWork        Capability = "claim_work"
	CapabilityRequestChanges   Capability = "request_changes"
	CapabilityProposeDocuments Capability = "propose_documents"
	CapabilityConfirmDocuments Capability = "confirm_documents"
	CapabilityManageMembership Capability = "manage_membership"
	CapabilitySetAssignee      Capability = "set_assignee"
	// CreateTasks covers task intake (REST POST /v1/tasks and MCP
	// create_task). It names the same roles that filed tasks under
	// operate_gates, and it is the one maintainer capability an execution
	// credential may exercise (req-accounts-and-membership AC-2.5, AC-3.4;
	// DEC-60; component-identity-membership).
	CapabilityCreateTasks Capability = "create_tasks"
	// OperateGates is the maintainer's factory-floor bundle: gate decisions
	// and task operations. Corpus authority and control-plane administration
	// remain separately named operator-only capabilities below.
	CapabilityOperateGates    Capability = "operate_gates"
	CapabilityRecoverWork     Capability = "recover_work"
	CapabilityManageWorkspace Capability = "manage_workspace"
	// ManageReferenceDocuments covers uploading, revising, and removing
	// informative reference documents, which are never authority and never
	// gate work (DEC-48). It is
	// deliberately distinct from confirm_documents, which keeps confirming or
	// dismissing normative documents operator-only (req-accounts-and-membership
	// AC-2.6, AC-2.7).
	CapabilityManageReferenceDocuments Capability = "manage_reference_documents"
	// ForumParticipate creates Forum threads and comments; executors and
	// higher hold it. ForumModerate resolves, archives, reopens, and links
	// threads, toggles humans_only, and graduates threads to tasks;
	// maintainers and higher hold it (req-accounts-and-membership AC-2.8).
	CapabilityForumParticipate Capability = "forum_participate"
	CapabilityForumModerate    Capability = "forum_moderate"
	// RunInterviews lets a Companion connection work on requirement interviews
	// and read active documents and decisions for them, without a claim. No
	// role holds it: a person needs propose_documents for the same acts.
	CapabilityRunInterviews Capability = "run_interviews"
)

// roleCapabilities is the single role-to-capability decision table (REQ-8,
// AC-8.1). Each role strictly subsumes the preceding bundle.
var roleCapabilities = map[WorkspaceRole]map[Capability]bool{
	WorkspaceRoleViewer: {
		CapabilityViewWorkspace: true,
	},
	WorkspaceRoleExecutor: {
		CapabilityViewWorkspace:    true,
		CapabilityClaimWork:        true,
		CapabilityRequestChanges:   true,
		CapabilityForumParticipate: true,
	},
	WorkspaceRoleContributor: {
		CapabilityViewWorkspace:    true,
		CapabilityClaimWork:        true,
		CapabilityRequestChanges:   true,
		CapabilityProposeDocuments: true,
		CapabilityForumParticipate: true,
	},
	WorkspaceRoleMaintainer: {
		CapabilityViewWorkspace:            true,
		CapabilityClaimWork:                true,
		CapabilityRequestChanges:           true,
		CapabilityProposeDocuments:         true,
		CapabilityCreateTasks:              true,
		CapabilitySetAssignee:              true,
		CapabilityOperateGates:             true,
		CapabilityRecoverWork:              true,
		CapabilityManageReferenceDocuments: true,
		CapabilityForumParticipate:         true,
		CapabilityForumModerate:            true,
	},
	WorkspaceRoleOperator: {
		CapabilityViewWorkspace:            true,
		CapabilityClaimWork:                true,
		CapabilityRequestChanges:           true,
		CapabilityProposeDocuments:         true,
		CapabilityConfirmDocuments:         true,
		CapabilityManageMembership:         true,
		CapabilityCreateTasks:              true,
		CapabilitySetAssignee:              true,
		CapabilityOperateGates:             true,
		CapabilityRecoverWork:              true,
		CapabilityManageReferenceDocuments: true,
		CapabilityManageWorkspace:          true,
		CapabilityForumParticipate:         true,
		CapabilityForumModerate:            true,
	},
}

// companionCapabilities is the hard non-operator ceiling of a Companion
// connection: it may hold only a subset of these capabilities
// (req-companion-connections AC-2.1; component-companions invariant 1;
// DEC-165(9)).
var companionCapabilities = []Capability{CapabilityForumParticipate, CapabilityClaimWork, CapabilityRequestChanges, CapabilityRunInterviews}

// companionStages are the stage names a Companion connection's
// allowed_stages may name. The name plan selects work orders whose stage is
// spec (req-companion-connections AC-2.3; component-companions invariant 2).
var companionStages = []string{"plan", "implement", "verify", "review", "risk"}

// CompanionCapabilities returns the admitted Companion capability set in a
// fresh slice, so a caller cannot widen the ceiling through it.
func CompanionCapabilities() []Capability {
	return append([]Capability(nil), companionCapabilities...)
}

// IsCompanionCapability reports whether capability is inside the Companion
// ceiling. An unknown capability is outside it.
func IsCompanionCapability(capability Capability) bool {
	for _, admitted := range companionCapabilities {
		if capability == admitted {
			return true
		}
	}
	return false
}

// CompanionStages returns the admitted Companion stage names in a fresh
// slice. An omitted or empty allowed_stages list admits no claim
// (component-companions invariant 2).
func CompanionStages() []string {
	return append([]string(nil), companionStages...)
}

// IsCompanionStage reports whether stage is an admitted Companion stage name.
// The comparison is exact: the factory stage name spec is not one.
func IsCompanionStage(stage string) bool {
	for _, admitted := range companionStages {
		if stage == admitted {
			return true
		}
	}
	return false
}

func RoleAllows(role WorkspaceRole, capability Capability) bool {
	return roleAllows(roleCapabilities, role, capability)
}

func roleAllows(bundles map[WorkspaceRole]map[Capability]bool, role WorkspaceRole, capability Capability) bool {
	return bundles[role][capability]
}

// RoleCapabilities enumerates a role's enabled bundle from roleCapabilities
// for presentation, in lexical order. It returns a fresh slice, so a caller
// cannot alter policy through it, and an unknown role holds nothing. The list
// is derived from the table rather than retyped, so a bundle edit reaches
// every served list at once (req-accounts-and-membership AC-5.1;
// component-identity-membership).
func RoleCapabilities(role WorkspaceRole) []Capability {
	return roleCapabilityList(roleCapabilities, role)
}

func roleCapabilityList(bundles map[WorkspaceRole]map[Capability]bool, role WorkspaceRole) []Capability {
	capabilities := make([]Capability, 0, len(bundles[role]))
	for capability := range bundles[role] {
		if roleAllows(bundles, role, capability) {
			capabilities = append(capabilities, capability)
		}
	}
	sort.Slice(capabilities, func(i, j int) bool { return capabilities[i] < capabilities[j] })
	return capabilities
}

// WorkspaceRoles enumerates the table's roles as the ascending role chain.
// Each role strictly subsumes the one below it (req-accounts-and-membership
// REQ-2), so ordering by enabled-bundle size yields the chain; lexical order
// only breaks ties deterministically. The slice is fresh on every call and no
// second list of roles exists (component-identity-membership).
func WorkspaceRoles() []WorkspaceRole {
	return workspaceRoleChain(roleCapabilities)
}

func workspaceRoleChain(bundles map[WorkspaceRole]map[Capability]bool) []WorkspaceRole {
	roles := make([]WorkspaceRole, 0, len(bundles))
	sizes := make(map[WorkspaceRole]int, len(bundles))
	for role := range bundles {
		roles = append(roles, role)
		sizes[role] = len(roleCapabilityList(bundles, role))
	}
	sort.Slice(roles, func(i, j int) bool {
		if sizes[roles[i]] != sizes[roles[j]] {
			return sizes[roles[i]] < sizes[roles[j]]
		}
		return roles[i] < roles[j]
	})
	return roles
}

type WorkspaceMembership struct {
	WorkspaceID string        `json:"workspace_id"`
	UserID      string        `json:"user_id"`
	Email       string        `json:"email,omitempty"`
	DisplayName string        `json:"display_name,omitempty"`
	Role        WorkspaceRole `json:"role"`
	CreatedAt   time.Time     `json:"created_at"`
}

// IdentityUser is a deployment-scoped account. Account provisioning is an
// instance-administration act and is deliberately separate from workspace
// membership capabilities (REQ-1/AC-1.2-AC-1.3).
type IdentityUser struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
}

// CallerIdentity is the deliberately narrow self-identity projection. Role,
// Capabilities, and Roles are present only when the caller supplied an
// authorized workspace context. Capabilities and Roles are presentation for
// the dashboard, derived from roleCapabilities; they never authorize a later
// request (req-accounts-and-membership AC-5.1; component-identity-membership).
//
// CanCreateWorkspaces is the caller's own workspace-creation right. The HTTP
// handler always computes it from the same predicate that admits
// POST /v1/workspaces and always serializes it, also when false; it is not a
// role or capability and depends on no workspace context (REQ-4, AC-1.4).
type CallerIdentity struct {
	ID                  string          `json:"id"`
	Email               string          `json:"email"`
	DisplayName         string          `json:"display_name"`
	Role                WorkspaceRole   `json:"role,omitempty"`
	Capabilities        []Capability    `json:"capabilities,omitempty"`
	Roles               []WorkspaceRole `json:"roles,omitempty"`
	CanCreateWorkspaces bool            `json:"can_create_workspaces"`
}

type MembershipGrant struct {
	Email     string        `json:"email"`
	Role      WorkspaceRole `json:"role"`
	SignInURL string        `json:"sign_in_url,omitempty"`
	Delivery  string        `json:"delivery,omitempty"`
	// Invitation reports that the grant created or refreshed a pending
	// invitation because the email had no active account. It never crosses
	// the wire: the HTTP handler issues a sign-in link only when it is true
	// (component-identity-membership).
	Invitation bool `json:"-"`
}

// IssuedSignInLink is secret-bearing and may only cross the operator response
// or outbound email boundary. Only TokenHash is persisted.
type IssuedSignInLink struct {
	Email     string    `json:"email"`
	Value     string    `json:"-"`
	ExpiresAt time.Time `json:"expires_at"`
}

type DashboardSession struct {
	ID        string
	UserID    string
	Value     string
	ExpiresAt time.Time
}

// WorkspaceInvitation is an unredeemed membership grant addressed to an email.
// Redemption and revocation both delete the row, so an invitation record is
// pending by construction and carries no account reference: inviting addresses
// an email and never resolves the deployment's user directory (REQ-3/AC-3.2).
type WorkspaceInvitation struct {
	WorkspaceID string        `json:"workspace_id"`
	Email       string        `json:"email"`
	Role        WorkspaceRole `json:"role"`
	// InvitedBy and its rendered name describe a workspace member the reader
	// already sees in the member list, so naming the inviter discloses nothing
	// the caller could not read from that list.
	InvitedBy            string    `json:"invited_by"`
	InvitedByDisplayName string    `json:"invited_by_display_name,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

// PersonalAccessToken is the non-secret view of a human credential. The bearer
// value is stored only as a hash and is returned exactly once from issuance, so
// no read path can reconstruct it (REQ-2, req-security-boundaries AC-2.1).
type PersonalAccessToken struct {
	ID                   string     `json:"id"`
	UserID               string     `json:"user_id"`
	Label                string     `json:"label"`
	DeploymentCredential bool       `json:"deployment_credential"`
	LastUsedAt           *time.Time `json:"last_used_at,omitempty"`
	RevokedAt            *time.Time `json:"revoked_at,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
}

// IssuedPersonalAccessToken carries the one-time bearer value. Issuance is the
// only operation that produces it; listing a token never does.
type IssuedPersonalAccessToken struct {
	PersonalAccessToken
	Value string `json:"value"`
}

// ForgeAuthorClass is the non-secret identity class recorded for a forge
// write. UserID is present only for user-attributed writes; credentials never
// enter this value or an event payload (req-delivery-and-forge REQ-6,
// REQ-1/AC-1.7; req-security-boundaries REQ-2).
type ForgeAuthorClass string

const (
	ForgeAuthorExecutingUser     ForgeAuthorClass = "executing_user"
	ForgeAuthorApprovingOperator ForgeAuthorClass = "approving_operator"
	ForgeAuthorWorkspace         ForgeAuthorClass = "workspace"
)

type ForgeAuthoringIdentity struct {
	DisplayName string           `json:"display_name,omitempty"`
	Class       ForgeAuthorClass `json:"class"`
	UserID      string           `json:"user_id,omitempty"`
}

// GitAuthorIdentity is the account identity copied into a dispatched child
// process's Git author and committer environment. It is not a forge secret.
type GitAuthorIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}
