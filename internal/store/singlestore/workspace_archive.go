package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// liveWorkspaceJoin joins the workspace of the role binding b and keeps only a
// workspace that is not archived. Every read that turns a role into access
// uses it in the statement that decides, so an archive applies to the next
// request without touching the binding rows.
const liveWorkspaceJoin = ` JOIN workspaces live ON live.id=b.workspace_id AND live.archived=FALSE `

// workspaceArchiveMigrationVersion adds the archive state to workspaces.
const workspaceArchiveMigrationVersion = 76

var workspaceArchiveColumns = []nullableColumn{
	{"workspaces", "archived", "BOOLEAN NOT NULL DEFAULT false"},
	{"workspaces", "archived_at", "DATETIME(6) NULL"},
	{"workspaces", "archived_by", "VARCHAR(191) NULL"},
}

// workspaceAccessClaim is the claim that every change of a workspace's roles
// or archive state takes after the registry locks. A commit that spans
// partitions can release its locks before its rows are visible, so the lock
// alone does not show the next holder what its predecessor wrote. The holder
// therefore names the last committed archive state and the last changed role:
// <0 or 1>:<user ID>:<role>. An empty user ID names no role, and an empty role
// after a user ID says that the user has none.
type workspaceAccessClaim struct {
	key, workspace string
	archived       bool
	userID         string
	role           core.WorkspaceRole
}

func workspaceAccessClaimKey(ws string) string { return "workspace-access:" + ws }

func (c workspaceAccessClaim) holder() string {
	state := "0"
	if c.archived {
		state = "1"
	}
	return state + ":" + c.userID + ":" + string(c.role)
}

// claimWorkspaceAccess takes the claim and waits until the state and the role
// that its holder names are visible to this transaction. A wait that runs out
// returns store.ErrRetryable, and the transaction rolls back with nothing
// written. The caller holds the registry locks.
func claimWorkspaceAccess(ctx context.Context, tx *sql.Tx, ws string) (workspaceAccessClaim, error) {
	claim := workspaceAccessClaim{key: workspaceAccessClaimKey(ws), workspace: ws}
	holder, err := claimKey(ctx, tx, claim.key)
	if err != nil || holder == "" {
		return claim, err
	}
	parts := strings.SplitN(holder, ":", 3)
	if len(parts) != 3 || parts[0] != "0" && parts[0] != "1" {
		return claim, errors.New("workspace access claim holder names no state")
	}
	claim.archived, claim.userID, claim.role = parts[0] == "1", parts[1], core.WorkspaceRole(parts[2])
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var archived bool
		if err := tx.QueryRowContext(ctx, `SELECT archived FROM workspaces WHERE id=?`, ws).Scan(&archived); errors.Is(err, sql.ErrNoRows) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		if archived != claim.archived {
			return false, nil
		}
		if claim.userID == "" {
			return true, nil
		}
		var role string
		if err := tx.QueryRowContext(ctx, `SELECT role FROM workspace_role_bindings WHERE workspace_id=? AND user_id=?`, ws, claim.userID).Scan(&role); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		return core.WorkspaceRole(role) == claim.role, nil
	})
	if err != nil {
		return claim, err
	}
	if !visible {
		return claim, fmt.Errorf("%w: the last access change of workspace %s is not visible", store.ErrRetryable, ws)
	}
	return claim, nil
}

// recordRole names the role this transaction wrote for userID, or its removal
// when role is empty, so the name commits with the release of the lock.
func (c workspaceAccessClaim) recordRole(ctx context.Context, tx *sql.Tx, userID string, role core.WorkspaceRole) error {
	c.userID, c.role = userID, role
	return setClaim(ctx, tx, c.key, c.holder())
}

// recordArchived names the archive state this transaction wrote and keeps the
// role that the claim named, which this transaction has already seen.
func (c workspaceAccessClaim) recordArchived(ctx context.Context, tx *sql.Tx, archived bool) error {
	c.archived = archived
	return setClaim(ctx, tx, c.key, c.holder())
}

// lockWorkspaceState locks the workspace row and reads its state under the
// lock. The caller already holds the registry locks and the access claim.
func lockWorkspaceState(ctx context.Context, tx *sql.Tx, id string) (name string, state store.WorkspaceArchiveState, err error) {
	var archivedAt sql.NullTime
	var archivedBy sql.NullString
	state.ID = id
	err = tx.QueryRowContext(ctx, `SELECT name,archived,archived_at,archived_by FROM workspaces WHERE id=? FOR UPDATE`, id).
		Scan(&name, &state.Archived, &archivedAt, &archivedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.WorkspaceArchiveState{}, store.WorkspaceArchiveNotFound(id)
	}
	if err != nil {
		return "", store.WorkspaceArchiveState{}, err
	}
	if state.Archived != (archivedAt.Valid && archivedBy.Valid) || archivedAt.Valid != archivedBy.Valid {
		return "", store.WorkspaceArchiveState{}, fmt.Errorf("workspace %s has an incomplete archive state", id)
	}
	if archivedAt.Valid {
		state.ArchivedAt = archivedAt.Time.UTC()
	}
	state.ArchivedBy = archivedBy.String
	return name, state, nil
}

// claimLiveWorkspace takes the access claim and the workspace row for a role
// change, and refuses an archived workspace as a missing one.
func claimLiveWorkspace(ctx context.Context, tx *sql.Tx, ws string) (workspaceAccessClaim, error) {
	claim, err := claimWorkspaceAccess(ctx, tx, ws)
	if err != nil {
		return claim, err
	}
	if err := identityWorkspace(ctx, tx, ws); err != nil {
		return claim, err
	}
	_, state, err := lockWorkspaceState(ctx, tx, ws)
	if err == nil && state.Archived {
		return claim, store.WorkspaceArchiveNotFound(ws)
	}
	return claim, err
}

// storedWorkspaceRoleTx reads the active person's stored role under the
// workspace lock, whatever the archive state is. The caller decides on it only
// for the archive command itself.
func storedWorkspaceRoleTx(ctx context.Context, tx *sql.Tx, id, userID string) (core.WorkspaceRole, error) {
	var role core.WorkspaceRole
	err := tx.QueryRowContext(ctx, `SELECT b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
		WHERE b.workspace_id=? AND b.user_id=? AND u.status='active'`, id, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// ArchiveWorkspace implements store.WorkspaceArchiveStore.
func (s *Store) ArchiveWorkspace(ctx context.Context, id, name string) (store.WorkspaceArchiveState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ArchiveWorkspace")
	userID, err := store.WorkspaceArchiveActor(ctx)
	if err != nil {
		return store.WorkspaceArchiveState{}, err
	}
	var result store.WorkspaceArchiveState
	if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocking); err != nil {
		return store.WorkspaceArchiveState{}, err
	}
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimWorkspaceAccess(ctx, tx, id)
		if err != nil {
			return err
		}
		stored, state, err := lockWorkspaceState(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocked); err != nil {
			return err
		}
		role, err := storedWorkspaceRoleTx(ctx, tx, id, userID)
		if err != nil {
			return err
		}
		if !core.RoleAllows(role, core.CapabilityManageWorkspace) {
			return store.WorkspaceArchiveNotFound(id)
		}
		if state.Archived {
			result = state
			return nil
		}
		if stored != name {
			return store.ErrWorkspaceNameMismatch
		}
		at := time.Now().UTC().Truncate(time.Microsecond)
		if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET archived=TRUE,archived_at=?,archived_by=? WHERE id=?`, at, userID, id); err != nil {
			return err
		}
		if _, err := appendWorkspaceEvent(ctx, tx, id, store.WorkspaceArchivedEvent, store.WorkspaceArchivedPayload(id, stored, userID, at)); err != nil {
			return err
		}
		if err := claim.recordArchived(ctx, tx, true); err != nil {
			return err
		}
		result = store.WorkspaceArchiveState{ID: id, Archived: true, ArchivedAt: at, ArchivedBy: userID, Changed: true}
		return store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveBeforeCommit)
	})
	if err != nil {
		return store.WorkspaceArchiveState{}, translateBackendConflict(err)
	}
	return result, nil
}

// RestoreWorkspace implements store.WorkspaceArchiveStore.
func (s *Store) RestoreWorkspace(ctx context.Context, id string) (store.WorkspaceArchiveState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RestoreWorkspace")
	userID, err := store.WorkspaceArchiveActor(ctx)
	if err != nil {
		return store.WorkspaceArchiveState{}, err
	}
	var result store.WorkspaceArchiveState
	if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocking); err != nil {
		return store.WorkspaceArchiveState{}, err
	}
	err = s.identityTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimWorkspaceAccess(ctx, tx, id)
		if err != nil {
			return err
		}
		name, state, err := lockWorkspaceState(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocked); err != nil {
			return err
		}
		if !state.Archived {
			role, err := storedWorkspaceRoleTx(ctx, tx, id, userID)
			if err != nil {
				return err
			}
			if role != core.WorkspaceRoleOperator {
				return store.WorkspaceArchiveNotFound(id)
			}
			result = state
			return nil
		}
		operated, err := archivedOperatorRows(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if len(operated) == 0 {
			return store.WorkspaceArchiveNotFound(id)
		}
		var configYAML string
		if err := tx.QueryRowContext(ctx, `SELECT config_yaml FROM workspaces WHERE id=?`, id).Scan(&configYAML); err != nil {
			return err
		}
		if err := store.CheckWorkspaceRestore(ctx, id, []byte(configYAML)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workspaces SET archived=FALSE,archived_at=NULL,archived_by=NULL WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := appendWorkspaceEvent(ctx, tx, id, store.WorkspaceRestoredEvent, store.WorkspaceRestoredPayload(id, name, userID)); err != nil {
			return err
		}
		if err := claim.recordArchived(ctx, tx, false); err != nil {
			return err
		}
		result = store.WorkspaceArchiveState{ID: id, Changed: true}
		return store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveBeforeCommit)
	})
	if err != nil {
		return store.WorkspaceArchiveState{}, translateBackendConflict(err)
	}
	return result, nil
}

// archivedOperatorRows is the only read that lets a role in an archived
// workspace count, and only the list and the restore call it. It returns the
// archived workspaces in which the active person holds the operator role, or
// only the one named by id.
func archivedOperatorRows(ctx context.Context, db s2log.Executor, userID, id string) ([]store.ArchivedWorkspace, error) {
	rows, err := backendRows(ctx, db, `SELECT w.id,w.name,w.archived_at,w.archived_by,COALESCE(a.display_name,'')
		FROM workspace_role_bindings b
		JOIN users u ON u.id=b.user_id
		JOIN workspaces w ON w.id=b.workspace_id
		LEFT JOIN users a ON a.id=w.archived_by
		WHERE b.user_id=? AND b.role='operator' AND u.status='active' AND w.archived=TRUE AND (?='' OR w.id=?)
		ORDER BY LOWER(w.name),w.id`, userID, id, id)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var result []store.ArchivedWorkspace
	for rows.Next() {
		var item store.ArchivedWorkspace
		if err := rows.Scan(&item.ID, &item.Name, &item.ArchivedAt, &item.ArchivedBy, &item.ArchivedByName); err != nil {
			return nil, translateBackendConflict(err)
		}
		item.ArchivedAt = item.ArchivedAt.UTC()
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return result, nil
}

// ListArchivedWorkspaces implements store.WorkspaceArchiveStore.
func (s *Store) ListArchivedWorkspaces(ctx context.Context) ([]store.ArchivedWorkspace, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListArchivedWorkspaces")
	userID, err := store.WorkspaceArchiveActor(ctx)
	if err != nil {
		return nil, err
	}
	return archivedOperatorRows(ctx, s.db, userID, "")
}

// WorkspaceArchived implements store.WorkspaceArchiveStore.
func (s *Store) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceArchived")
	var archived bool
	err := backendRow(ctx, s.db, `SELECT archived FROM workspaces WHERE id=?`, id).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return false, store.WorkspaceArchiveNotFound(id)
	}
	return archived, translateBackendConflict(err)
}

// WorkspaceArchivePreview implements store.WorkspaceArchiveStore. One
// statement reads the state and both counts, so they come from one snapshot,
// and one clock reading decides every claim.
func (s *Store) WorkspaceArchivePreview(ctx context.Context, id string) (store.WorkspaceArchivePreview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceArchivePreview")
	now := store.WorkspaceArchiveNow(ctx)
	var preview store.WorkspaceArchivePreview
	err := backendRow(ctx, s.db, `SELECT
		(SELECT COUNT(*) FROM tasks WHERE workspace_id=? AND state NOT IN (?,?)),
		(SELECT COUNT(*) FROM work_orders WHERE workspace_id=? AND `+store.LiveClaimSQL("?")+`)
		FROM workspaces WHERE id=? AND archived=FALSE`,
		id, string(core.TaskMerged), string(core.TaskClosed), id, now, now, id).
		Scan(&preview.UnfinishedTasks, &preview.LiveClaims)
	if errors.Is(err, sql.ErrNoRows) {
		return store.WorkspaceArchivePreview{}, store.WorkspaceArchiveNotFound(id)
	}
	if err != nil {
		return store.WorkspaceArchivePreview{}, translateBackendConflict(err)
	}
	return preview, nil
}

// WorkspaceRunStates implements store.WorkspaceArchiveStore. One statement
// reads the states and the counts, so they come from one snapshot.
func (s *Store) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceRunStates")
	workspaces, events, args := "", "", []any{store.WorkspaceRestoredEvent}
	if len(ids) > 0 {
		marks := "(?" + strings.Repeat(",?", len(ids)-1) + ")"
		workspaces, events = " WHERE w.id IN "+marks, " AND workspace_id IN "+marks
		// The names are bound twice, for the events and for the workspaces.
		for range 2 {
			for _, id := range ids {
				args = append(args, id)
			}
		}
	}
	rows, err := backendRows(ctx, s.db, `SELECT w.id,w.archived,COALESCE(r.restores,0)
		FROM workspaces w
		LEFT JOIN (SELECT workspace_id,COUNT(*) AS restores FROM events_columnstore
			WHERE task_id IS NULL AND kind=?`+events+` GROUP BY workspace_id) r ON r.workspace_id=w.id`+workspaces, args...)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	states := map[string]store.WorkspaceRunState{}
	for rows.Next() {
		var id string
		var state store.WorkspaceRunState
		if err := rows.Scan(&id, &state.Archived, &state.Restores); err != nil {
			return nil, translateBackendConflict(err)
		}
		states[id] = state
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return states, nil
}
