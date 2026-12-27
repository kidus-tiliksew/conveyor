package singlestore

// DEC-38: this aggregate follows component-identity-membership and component-persistence.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// AuthorizeDeployment derives deployment authority from the active account's
// current operator bindings in workspaces that are not archived. Persisted
// credential scope is only a protocol boundary and never sufficient authority
// on its own.
func (s *Store) AuthorizeDeployment(ctx context.Context, userID string, capability core.Capability) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AuthorizeDeployment")
	// Deployment-scoped calls are restricted to live workspace operators, but
	// they may exercise any capability in the operator bundle. This preserves
	// legacy/non-workspace-scoped factory operations while keeping capabilities
	// absent from lower roles behind the operator boundary.
	if !core.RoleAllows(core.WorkspaceRoleOperator, capability) {
		return false, nil
	}
	var allowed bool
	err := backendRow(ctx, s.db, `SELECT EXISTS (
		SELECT 1
		FROM users u
		JOIN workspace_role_bindings b ON b.user_id=u.id`+liveWorkspaceJoin+`
		WHERE u.id=? AND u.status='active' AND b.role='operator'
	)`, userID).Scan(&allowed)
	return allowed, translateBackendConflict(err)
}

// AuthorizeInstanceAdministration answers whether the active user owns the
// sole deployment_credential marker. No role, binding, or credential scope
// participates (DEC-75(1)).
func (s *Store) AuthorizeInstanceAdministration(ctx context.Context, userID string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AuthorizeInstanceAdministration")
	if userID == "" {
		return false, nil
	}
	var allowed bool
	err := backendRow(ctx, s.db, `SELECT EXISTS (
		SELECT 1
		FROM user_tokens t
		JOIN users u ON u.id=t.user_id
		WHERE t.deployment_credential=TRUE AND t.user_id=? AND u.status='active'
	)`, userID).Scan(&allowed)
	return allowed, translateBackendConflict(err)
}

func (s *Store) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AuthorizeWorkspace")
	role, bound, err := s.workspaceRole(ctx, userID, workspaceID)
	if err != nil {
		return false, err
	}
	return bound && core.RoleAllows(role, capability), nil
}

func (s *Store) AuthorizeWorkspaceUsers(ctx context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AuthorizeWorkspaceUsers")
	out := make(map[string]bool, len(userIDs))
	args := make([]any, 1, len(userIDs)+1)
	args[0] = workspaceID
	for _, userID := range userIDs {
		out[userID] = false
		args = append(args, userID)
	}
	if len(userIDs) == 0 {
		return out, nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(userIDs)), ",")
	rows, err := backendRows(ctx, s.db, `SELECT b.user_id,b.role FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.workspace_id=? AND b.user_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	return readS2BatchPermissions(rows, out, capability)
}

// s2BatchPermissionRows is the part of a query result that a batch permission
// read uses, so a test can supply rows that fail partway.
type s2BatchPermissionRows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}

// readS2BatchPermissions fills out from one role row per person. A read can
// stop on an error after it already allowed some people, so an error returns
// no map: a caller must never act on part of the answers.
func readS2BatchPermissions(rows s2BatchPermissionRows, out map[string]bool, capability core.Capability) (map[string]bool, error) {
	defer rows.Close()
	for rows.Next() {
		var userID string
		var role core.WorkspaceRole
		if err := rows.Scan(&userID, &role); err != nil {
			return nil, translateBackendConflict(err)
		}
		out[userID] = core.RoleAllows(role, capability)
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return out, nil
}

// AuthorizeWorkspaceCapabilities issues AuthorizeWorkspace's single binding
// read once and answers every requested capability from that role
// (component-identity-membership, Capability batches).
func (s *Store) AuthorizeWorkspaceCapabilities(ctx context.Context, userID, workspaceID string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AuthorizeWorkspaceCapabilities")
	out := make(map[core.Capability]bool, len(capabilities))
	if len(capabilities) == 0 {
		return out, nil
	}
	role, bound, err := s.workspaceRole(ctx, userID, workspaceID)
	if err != nil {
		return nil, err
	}
	for _, capability := range capabilities {
		out[capability] = bound && core.RoleAllows(role, capability)
	}
	return out, nil
}

func (s *Store) workspaceRole(ctx context.Context, userID, workspaceID string) (core.WorkspaceRole, bool, error) {
	return store.MemoizeWorkspaceRole(ctx, userID, workspaceID, func() (core.WorkspaceRole, bool, error) {
		var role core.WorkspaceRole
		err := backendRow(ctx, s.db, `SELECT b.role FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.workspace_id=? AND b.user_id=?`, workspaceID, userID).Scan(&role)
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, translateBackendConflict(err)
		}
		return role, true, nil
	})
}

func (s *Store) ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspacesForUser")
	rows, err := backendRows(ctx, s.db, `SELECT w.id,w.name,w.config_version,w.created_at
		FROM workspaces w JOIN workspace_role_bindings b ON b.workspace_id=w.id
		WHERE b.user_id=? AND w.archived=FALSE ORDER BY lower(w.name),w.id`, userID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []core.Workspace
	for rows.Next() {
		var item core.Workspace
		if err := rows.Scan(&item.ID, &item.Name, &item.ConfigVersion, &item.CreatedAt); err != nil {
			return nil, translateBackendConflict(err)
		}
		result = append(result, item)
	}
	return result, translateBackendConflict(rows.Err())
}

func (s *Store) ListWorkspaceMembers(ctx context.Context, requesterUserID, workspaceID string) ([]core.WorkspaceMembership, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaceMembers")
	allowed, err := s.AuthorizeWorkspace(ctx, requesterUserID, workspaceID, core.CapabilityViewWorkspace)
	if err != nil || !allowed {
		return nil, translateBackendConflict(err)
	}
	rows, err := backendRows(ctx, s.db, `SELECT b.workspace_id,b.user_id,u.email,u.display_name,b.role,b.created_at
		FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
		WHERE b.workspace_id=? ORDER BY lower(u.display_name),u.id`, workspaceID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []core.WorkspaceMembership
	for rows.Next() {
		var item core.WorkspaceMembership
		if err := rows.Scan(&item.WorkspaceID, &item.UserID, &item.Email, &item.DisplayName, &item.Role, &item.CreatedAt); err != nil {
			return nil, translateBackendConflict(err)
		}
		result = append(result, item)
	}
	return result, translateBackendConflict(rows.Err())
}

// ListWorkspaceInvitations returns the workspace's unredeemed invitations. Rows
// are deleted on redemption and on revocation, so the table holds pending
// invitations only and the read needs no status predicate. The caller is
// authorized at the HTTP capability boundary, like RevokeWorkspaceInvitation.
func (s *Store) ListWorkspaceInvitations(ctx context.Context, workspaceID string) ([]core.WorkspaceInvitation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaceInvitations")
	rows, err := backendRows(ctx, s.db, `SELECT i.workspace_id,i.email,i.role,i.invited_by,COALESCE(u.display_name,''),i.created_at
		FROM workspace_membership_invitations i LEFT JOIN users u ON u.id=i.invited_by
		WHERE i.workspace_id=? ORDER BY i.created_at DESC,i.email`, workspaceID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []core.WorkspaceInvitation
	for rows.Next() {
		var item core.WorkspaceInvitation
		if err := rows.Scan(&item.WorkspaceID, &item.Email, &item.Role, &item.InvitedBy, &item.InvitedByDisplayName, &item.CreatedAt); err != nil {
			return nil, translateBackendConflict(err)
		}
		result = append(result, item)
	}
	return result, translateBackendConflict(rows.Err())
}

func (s *Store) GrantWorkspaceRole(ctx context.Context, email, workspaceID string, role core.WorkspaceRole) (core.MembershipGrant, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GrantWorkspaceRole")
	email, c, err := store.ValidateGrantInput(ctx, email, role)
	if err != nil {
		return core.MembershipGrant{}, err
	}
	r := core.MembershipGrant{Email: email, Role: role}
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		// The claim comes before the invitation branch, because an invitation to
		// an archived workspace would also change who can restore it.
		claim, err := claimLiveWorkspace(ctx, tx, workspaceID)
		if err != nil {
			return translateBackendConflict(err)
		}
		var actorID string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=?", c.OwnerUserID).Scan(&actorID); err != nil {
			return identityNotFound(err)
		}
		var uid string
		lookup := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE email=? AND status='active'", email).Scan(&uid)
		invitation := errors.Is(lookup, sql.ErrNoRows)
		if lookup != nil && !invitation {
			return translateBackendConflict(lookup)
		}
		if invitation {
			if _, err := tx.ExecContext(ctx, "INSERT INTO workspace_membership_invitations(workspace_id,email,role,invited_by) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE role=VALUES(role),invited_by=VALUES(invited_by),created_at=CURRENT_TIMESTAMP(6)", workspaceID, email, role, c.OwnerUserID); err != nil {
				return translateBackendConflict(err)
			}
		} else {
			if err := setMemberRole(ctx, tx, claim, uid, role); err != nil {
				return translateBackendConflict(err)
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_membership_invitations WHERE workspace_id=? AND email=?", workspaceID, email); err != nil {
				return translateBackendConflict(err)
			}
		}
		_, err = appendWorkspaceEvent(ctx, tx, workspaceID, "workspace.membership_granted", map[string]any{"workspace_id": workspaceID, "email": email, "role": role, "invitation": invitation, "granted_by": c.OwnerUserID})
		r.Invitation = invitation
		return translateBackendConflict(err)
	})
	return r, translateBackendConflict(err)
}

// setMemberRole gives the account the role in place of any role it has. It
// refuses to lower the last operator, and it clears the assignments of a member
// who can no longer claim work. The caller's claim shows the last role change
// of the workspace, so the count of operators includes it.
func setMemberRole(ctx context.Context, tx *sql.Tx, claim workspaceAccessClaim, uid string, role core.WorkspaceRole) error {
	ws := claim.workspace
	var previous core.WorkspaceRole
	if err := tx.QueryRowContext(ctx, "SELECT role FROM workspace_role_bindings WHERE workspace_id=? AND user_id=?", ws, uid).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return translateBackendConflict(err)
	}
	if previous == core.WorkspaceRoleOperator && role != previous {
		if err := guardLastOperator(ctx, tx, ws); err != nil {
			return translateBackendConflict(err)
		}
	}
	if _, err := activityExec(ctx, tx, ws, "INSERT INTO workspace_role_bindings(workspace_id,user_id,role) VALUES(?,?,?) ON DUPLICATE KEY UPDATE role=VALUES(role),updated_at=CURRENT_TIMESTAMP(6)", ws, uid, role); err != nil {
		return translateBackendConflict(err)
	}
	if err := claim.recordRole(ctx, tx, uid, role); err != nil {
		return translateBackendConflict(err)
	}
	if core.RoleAllows(previous, core.CapabilityClaimWork) && !core.RoleAllows(role, core.CapabilityClaimWork) {
		return clearMemberAssignments(ctx, tx, ws, uid)
	}
	return nil
}
func guardLastOperator(ctx context.Context, tx *sql.Tx, ws string) error {
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_role_bindings WHERE workspace_id=? AND role='operator'", ws).Scan(&count); err != nil {
		return translateBackendConflict(err)
	}
	if count <= 1 {
		return store.ErrLastWorkspaceOperator
	}
	return nil
}
func (s *Store) RevokeWorkspaceInvitation(ctx context.Context, email, workspaceID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkspaceInvitation")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return translateBackendConflict(err)
	}
	c, ok := store.CredentialFromContext(ctx)
	if !ok {
		return errors.New("authenticated user credential is required")
	}
	return s.identityTx(ctx, func(tx *sql.Tx) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationRevokeLocked); err != nil {
			return err
		}
		r, err := tx.ExecContext(ctx, "DELETE FROM workspace_membership_invitations WHERE workspace_id=? AND email=?", workspaceID, email)
		if err != nil {
			return translateBackendConflict(err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return translateBackendConflict(err)
		}
		if n == 0 {
			return store.ErrNotFound
		}
		// The person's link must stop working with the invitation, and a link
		// does not record which invitation or act issued it. So every unused link
		// of the address ends, also one that names an account. Another workspace
		// that still invites the address can send a fresh link. The claim also
		// ends a link that was committed a moment ago and that the update cannot
		// see yet.
		if _, err := claimKey(ctx, tx, signInLinkClaimKey(email)); err != nil {
			return translateBackendConflict(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE invitation_signin_tokens SET redeemed_at=CURRENT_TIMESTAMP(6) WHERE email=? AND redeemed_at IS NULL", email); err != nil {
			return translateBackendConflict(err)
		}
		if err := setClaim(ctx, tx, signInLinkClaimKey(email), signInLinkClaimNone); err != nil {
			return translateBackendConflict(err)
		}
		_, err = appendWorkspaceEvent(ctx, tx, workspaceID, "workspace.membership_revoked", map[string]any{"workspace_id": workspaceID, "email": email, "invitation": true, "revoked_by": c.OwnerUserID})
		return translateBackendConflict(err)
	})
}
func (s *Store) RevokeWorkspaceRole(ctx context.Context, userID, workspaceID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkspaceRole")
	return s.identityTx(ctx, func(tx *sql.Tx) error {
		// An archived workspace refuses the removal as a missing one does.
		claim, err := claimLiveWorkspace(ctx, tx, workspaceID)
		if err != nil {
			return translateBackendConflict(err)
		}
		var role core.WorkspaceRole
		if err := tx.QueryRowContext(ctx, "SELECT role FROM workspace_role_bindings WHERE workspace_id=? AND user_id=?", workspaceID, userID).Scan(&role); err != nil {
			return identityNotFound(err)
		}
		if role == core.WorkspaceRoleOperator {
			if err := guardLastOperator(ctx, tx, workspaceID); err != nil {
				return translateBackendConflict(err)
			}
		}
		if _, err := activityExec(ctx, tx, workspaceID, "DELETE FROM workspace_role_bindings WHERE workspace_id=? AND user_id=?", workspaceID, userID); err != nil {
			return translateBackendConflict(err)
		}
		if err := claim.recordRole(ctx, tx, userID, ""); err != nil {
			return translateBackendConflict(err)
		}
		if err := clearMemberAssignments(ctx, tx, workspaceID, userID); err != nil {
			return translateBackendConflict(err)
		}
		_, err = appendWorkspaceEvent(ctx, tx, workspaceID, "workspace.membership_revoked", map[string]any{"workspace_id": workspaceID, "user_id": userID})
		return translateBackendConflict(err)
	})
}

// These cascades belong to the membership command; no sibling task APIs are implemented.
func clearMemberAssignments(ctx context.Context, tx *sql.Tx, ws, uid string) error {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM tasks WHERE workspace_id=? AND assignee_user_id=? FOR UPDATE", ws, uid)
	if err != nil {
		return translateBackendConflict(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return translateBackendConflict(err)
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return translateBackendConflict(err)
	}
	for _, id := range ids {
		if _, err = activityExec(ctx, tx, ws, "UPDATE tasks SET assignee_user_id=NULL WHERE workspace_id=? AND id=?", ws, id); err != nil {
			return translateBackendConflict(err)
		}
		actor := store.ActorFromContext(ctx)
		if _, err = writeRow(ctx, tx, rowWrite{table: "events_columnstore", operation: "INSERT", values: map[string]any{"workspace_id": ws, "task_id": id, "kind": "task.assignee.cleared", "actor_id": actor.ID, "actor_role": string(actor.Role), "payload_json": []byte(core.JSONPayload(map[string]any{"assignee_user_id": "", "revoked_user_id": uid}))}}); err != nil {
			return translateBackendConflict(err)
		}
	}
	return nil
}
