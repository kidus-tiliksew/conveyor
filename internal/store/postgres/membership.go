package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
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
	err := s.boundary.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1
		FROM users u
		JOIN workspace_role_bindings b ON b.user_id=u.id`+liveWorkspaceJoin+`
		WHERE u.id=$1 AND u.status='active' AND b.role='operator'
	)`, userID).Scan(&allowed)
	return allowed, err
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
	err := s.boundary.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1
		FROM user_tokens t
		JOIN users u ON u.id=t.user_id
		WHERE t.deployment_credential AND t.user_id=$1 AND u.status='active'
	)`, userID).Scan(&allowed)
	return allowed, err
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
	for _, userID := range userIDs {
		out[userID] = false
	}
	if len(userIDs) == 0 {
		return out, nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT b.user_id,b.role FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.workspace_id=$1 AND b.user_id=ANY($2::text[])`, workspaceID, userIDs)
	if err != nil {
		return nil, err
	}
	return readPGBatchPermissions(rows, out, capability)
}

// pgBatchPermissionRows is the part of a query result that a batch permission
// read uses, so a test can supply rows that fail partway.
type pgBatchPermissionRows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}

// readPGBatchPermissions fills out from one role row per person. A read can
// stop on an error after it already allowed some people, so an error returns
// no map: a caller must never act on part of the answers.
func readPGBatchPermissions(rows pgBatchPermissionRows, out map[string]bool, capability core.Capability) (map[string]bool, error) {
	defer rows.Close()
	for rows.Next() {
		var userID string
		var role core.WorkspaceRole
		if err := rows.Scan(&userID, &role); err != nil {
			return nil, err
		}
		out[userID] = core.RoleAllows(role, capability)
	}
	if err := rows.Err(); err != nil {
		return nil, err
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
		err := s.boundary.QueryRow(ctx, `SELECT b.role FROM workspace_role_bindings b`+liveWorkspaceJoin+`WHERE b.workspace_id=$1 AND b.user_id=$2`, workspaceID, userID).Scan(&role)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return role, true, nil
	})
}

func (s *Store) ListWorkspacesForUser(ctx context.Context, userID string) ([]core.Workspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspacesForUser")
	rows, err := s.boundary.Query(ctx, `SELECT w.id,w.name,w.config_version,w.created_at
		FROM workspaces w JOIN workspace_role_bindings b ON b.workspace_id=w.id
		WHERE b.user_id=$1 AND NOT w.archived ORDER BY lower(w.name),w.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.Workspace
	for rows.Next() {
		var item core.Workspace
		if err := rows.Scan(&item.ID, &item.Name, &item.ConfigVersion, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) ListWorkspaceMembers(ctx context.Context, requesterUserID, workspaceID string) ([]core.WorkspaceMembership, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaceMembers")
	allowed, err := s.AuthorizeWorkspace(ctx, requesterUserID, workspaceID, core.CapabilityViewWorkspace)
	if err != nil || !allowed {
		return nil, err
	}
	rows, err := s.boundary.Query(ctx, `SELECT b.workspace_id,b.user_id,u.email,u.display_name,b.role,b.created_at
		FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
		WHERE b.workspace_id=$1 ORDER BY lower(u.display_name),u.id`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.WorkspaceMembership
	for rows.Next() {
		var item core.WorkspaceMembership
		if err := rows.Scan(&item.WorkspaceID, &item.UserID, &item.Email, &item.DisplayName, &item.Role, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

// ListWorkspaceInvitations returns the workspace's unredeemed invitations. Rows
// are deleted on redemption and on revocation, so the table holds pending
// invitations only and the read needs no status predicate. The caller is
// authorized at the HTTP capability boundary, like RevokeWorkspaceInvitation.
func (s *Store) ListWorkspaceInvitations(ctx context.Context, workspaceID string) ([]core.WorkspaceInvitation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkspaceInvitations")
	rows, err := s.boundary.Query(ctx, `SELECT i.workspace_id,i.email,i.role,i.invited_by,COALESCE(u.display_name,''),i.created_at
		FROM workspace_membership_invitations i LEFT JOIN users u ON u.id=i.invited_by
		WHERE i.workspace_id=$1 ORDER BY i.created_at DESC,i.email`, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.WorkspaceInvitation
	for rows.Next() {
		var item core.WorkspaceInvitation
		if err := rows.Scan(&item.WorkspaceID, &item.Email, &item.Role, &item.InvitedBy, &item.InvitedByDisplayName, &item.CreatedAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) GrantWorkspaceRole(ctx context.Context, email, workspaceID string, role core.WorkspaceRole) (core.MembershipGrant, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GrantWorkspaceRole")
	email, credential, err := store.ValidateGrantInput(ctx, email, role)
	if err != nil {
		return core.MembershipGrant{}, err
	}
	result := core.MembershipGrant{Email: email, Role: role}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockIdentityEmail(ctx, tx, email); err != nil {
			return err
		}
		// Serialize role transitions with revocation and archive so two
		// concurrent changes cannot each demote the last operator, race
		// assignment cleanup, or change a role in an archived workspace. The
		// lock comes before the invitation branch, because an invitation to an
		// archived workspace would also change who can restore it.
		if err := lockLiveWorkspace(ctx, tx, workspaceID); err != nil {
			return err
		}
		var userID string
		lookupErr := tx.QueryRow(ctx, `SELECT id FROM users WHERE email=$1 AND status='active'`, email).Scan(&userID)
		if errors.Is(lookupErr, pgx.ErrNoRows) {
			_, insertErr := tx.Exec(ctx, `INSERT INTO workspace_membership_invitations(workspace_id,email,role,invited_by)
				VALUES($1,$2,$3,$4) ON CONFLICT(workspace_id,email) DO UPDATE SET role=excluded.role,invited_by=excluded.invited_by,created_at=now()`, workspaceID, email, role, credential.OwnerUserID)
			if insertErr != nil {
				return insertErr
			}
		} else if lookupErr != nil {
			return lookupErr
		} else {
			if err := setMemberRoleTx(ctx, tx, q, workspaceID, userID, role); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM workspace_membership_invitations WHERE workspace_id=$1 AND email=$2`, workspaceID, email); err != nil {
				return err
			}
		}
		result.Invitation = errors.Is(lookupErr, pgx.ErrNoRows)
		return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{Kind: "workspace.membership_granted", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspaceID, "email": email, "role": role, "invitation": result.Invitation,
			"granted_by": credential.OwnerUserID,
		})})
	})
	return result, err
}

// setMemberRoleTx gives the account the role in place of any role it has. It
// refuses to lower the last operator, and it clears the assignments of a member
// who can no longer claim work. The caller holds the workspace row lock, so no
// other role change can alter the count of operators before this one commits.
func setMemberRoleTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, userID string, role core.WorkspaceRole) error {
	var previousRole core.WorkspaceRole
	roleErr := tx.QueryRow(ctx, `SELECT role FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspaceID, userID).Scan(&previousRole)
	if roleErr != nil && !errors.Is(roleErr, pgx.ErrNoRows) {
		return roleErr
	}
	if roleErr == nil && previousRole == core.WorkspaceRoleOperator && role != core.WorkspaceRoleOperator {
		var operators int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND role=$2`, workspaceID, core.WorkspaceRoleOperator).Scan(&operators); err != nil {
			return err
		}
		if operators <= 1 {
			return store.ErrLastWorkspaceOperator
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workspace_role_bindings(workspace_id,user_id,role)
		VALUES($1,$2,$3) ON CONFLICT(workspace_id,user_id) DO UPDATE SET role=excluded.role,updated_at=now()
	`, workspaceID, userID, role); err != nil {
		return err
	}
	if roleErr == nil && core.RoleAllows(previousRole, core.CapabilityClaimWork) && !core.RoleAllows(role, core.CapabilityClaimWork) {
		return clearMemberAssignmentsTx(ctx, tx, q, workspaceID, userID)
	}
	return nil
}

// RevokeWorkspaceInvitation removes only an unredeemed invitation. The caller
// is authorized at the HTTP capability boundary and still must carry the
// authenticated operator credential used for the audit record.
func (s *Store) RevokeWorkspaceInvitation(ctx context.Context, email, workspaceID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkspaceInvitation")
	email, err := normalizeIdentityEmail(email)
	if err != nil {
		return err
	}
	credential, ok := store.CredentialFromContext(ctx)
	if !ok {
		return errors.New("authenticated user credential is required")
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockIdentityEmail(ctx, tx, email); err != nil {
			return err
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookInvitationRevokeLocked); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, `DELETE FROM workspace_membership_invitations WHERE workspace_id=$1 AND email=$2`, workspaceID, email)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return fmt.Errorf("%w: workspace membership invitation", store.ErrNotFound)
		}
		// The person's link must stop working with the invitation, and a link
		// does not record which invitation or act issued it. So every unused link
		// of the address ends, also one that names an account. Another workspace
		// that still invites the address can send a fresh link.
		if _, err := tx.Exec(ctx, `UPDATE invitation_signin_tokens SET redeemed_at=now() WHERE email=$1 AND redeemed_at IS NULL`, email); err != nil {
			return err
		}
		return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{Kind: "workspace.membership_revoked", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspaceID, "email": email, "invitation": true, "revoked_by": credential.OwnerUserID,
		})})
	})
}

func (s *Store) RevokeWorkspaceRole(ctx context.Context, userID, workspaceID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkspaceRole")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// Serialize membership revocations per workspace so concurrent operator
		// removals cannot each observe another operator and leave none behind.
		// An archived workspace refuses the removal as a missing one does.
		if err := lockLiveWorkspace(ctx, tx, workspaceID); err != nil {
			return err
		}
		var role core.WorkspaceRole
		if err := tx.QueryRow(ctx, `SELECT role FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspaceID, userID).Scan(&role); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: workspace membership", store.ErrNotFound)
			}
			return err
		}
		if role == core.WorkspaceRoleOperator {
			var operators int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_role_bindings WHERE workspace_id=$1 AND role=$2`, workspaceID, core.WorkspaceRoleOperator).Scan(&operators); err != nil {
				return err
			}
			if operators <= 1 {
				return store.ErrLastWorkspaceOperator
			}
		}
		result, err := tx.Exec(ctx, `DELETE FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2`, workspaceID, userID)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return fmt.Errorf("%w: workspace membership", store.ErrNotFound)
		}
		if err := clearMemberAssignmentsTx(ctx, tx, q, workspaceID, userID); err != nil {
			return err
		}
		return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), q, core.Event{Kind: "workspace.membership_revoked", Payload: core.JSONPayload(map[string]any{
			"workspace_id": workspaceID, "user_id": userID,
		})})
	})
}

func clearMemberAssignmentsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, userID string) error {
	rows, err := tx.Query(ctx, `UPDATE tasks SET assignee_user_id=NULL
		WHERE workspace_id=$1 AND assignee_user_id=$2
		RETURNING id`, workspaceID, userID)
	if err != nil {
		return err
	}
	var taskIDs []string
	for rows.Next() {
		var taskID string
		if err = rows.Scan(&taskID); err != nil {
			rows.Close()
			return err
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, taskID := range taskIDs {
		if err = insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "task.assignee.cleared", Payload: core.JSONPayload(map[string]any{
			"assignee_user_id": "", "revoked_user_id": userID,
		})}); err != nil {
			return err
		}
	}
	return nil
}
