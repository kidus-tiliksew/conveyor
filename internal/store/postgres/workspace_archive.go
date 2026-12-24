package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// liveWorkspaceJoin joins the workspace of the role binding b and keeps only a
// workspace that is not archived. Every read that turns a role into access
// uses it in the statement that decides, so an archive applies to the next
// request without touching the binding rows.
const liveWorkspaceJoin = ` JOIN workspaces live ON live.id=b.workspace_id AND NOT live.archived `

// lockWorkspaceState locks the workspace row and reads its state under the
// lock. Role changes take the same lock before they read a binding, so a role
// change and an archive never both decide on what the other is changing.
func lockWorkspaceState(ctx context.Context, tx pgx.Tx, id string) (name string, state store.WorkspaceArchiveState, err error) {
	var archivedAt pgtype.Timestamptz
	var archivedBy pgtype.Text
	state.ID = id
	err = tx.QueryRow(ctx, `SELECT name,archived,archived_at,archived_by FROM workspaces WHERE id=$1 FOR UPDATE`, id).
		Scan(&name, &state.Archived, &archivedAt, &archivedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", store.WorkspaceArchiveState{}, store.WorkspaceArchiveNotFound(id)
	}
	if err != nil {
		return "", store.WorkspaceArchiveState{}, err
	}
	if archivedAt.Valid {
		state.ArchivedAt = archivedAt.Time.UTC()
	}
	state.ArchivedBy = archivedBy.String
	return name, state, nil
}

// lockLiveWorkspace locks the workspace row for a role change and refuses an
// archived workspace as a missing one.
func lockLiveWorkspace(ctx context.Context, tx pgx.Tx, id string) error {
	_, state, err := lockWorkspaceState(ctx, tx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && state.Archived {
		return fmt.Errorf("%w: workspace membership", store.ErrNotFound)
	}
	return err
}

// storedWorkspaceRoleTx reads the active person's stored role under the
// workspace lock, whatever the archive state is. The caller decides on it only
// for the archive command itself.
func storedWorkspaceRoleTx(ctx context.Context, tx pgx.Tx, id, userID string) (core.WorkspaceRole, error) {
	var role core.WorkspaceRole
	err := tx.QueryRow(ctx, `SELECT b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id
		WHERE b.workspace_id=$1 AND b.user_id=$2 AND u.status='active'`, id, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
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
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocking); err != nil {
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
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET archived=true,archived_at=$2,archived_by=$3 WHERE id=$1`, id, at, userID); err != nil {
			return err
		}
		if err := insertWorkspaceEvent(store.WithWorkspace(ctx, id), q, core.Event{Kind: store.WorkspaceArchivedEvent, At: at, Payload: core.JSONPayload(store.WorkspaceArchivedPayload(id, stored, userID, at))}); err != nil {
			return err
		}
		result = store.WorkspaceArchiveState{ID: id, Archived: true, ArchivedAt: at, ArchivedBy: userID, Changed: true}
		return store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveBeforeCommit)
	})
	if err != nil {
		return store.WorkspaceArchiveState{}, err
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
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveLocking); err != nil {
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
		if err := tx.QueryRow(ctx, `SELECT config_yaml FROM workspaces WHERE id=$1`, id).Scan(&configYAML); err != nil {
			return err
		}
		if err := store.CheckWorkspaceRestore(ctx, id, []byte(configYAML)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET archived=false,archived_at=NULL,archived_by=NULL WHERE id=$1`, id); err != nil {
			return err
		}
		if err := insertWorkspaceEvent(store.WithWorkspace(ctx, id), q, core.Event{Kind: store.WorkspaceRestoredEvent, Payload: core.JSONPayload(store.WorkspaceRestoredPayload(id, name, userID))}); err != nil {
			return err
		}
		result = store.WorkspaceArchiveState{ID: id, Changed: true}
		return store.RunIdentityTestHook(ctx, store.IdentityHookWorkspaceArchiveBeforeCommit)
	})
	if err != nil {
		return store.WorkspaceArchiveState{}, err
	}
	return result, nil
}

// archivedOperatorRows is the only read that lets a role in an archived
// workspace count, and only the list and the restore call it. It returns the
// archived workspaces in which the active person holds the operator role, or
// only the one named by id.
func archivedOperatorRows(ctx context.Context, q rowsQuerier, userID, id string) ([]store.ArchivedWorkspace, error) {
	rows, err := q.Query(ctx, `SELECT w.id,w.name,w.archived_at,w.archived_by,COALESCE(a.display_name,'')
		FROM workspace_role_bindings b
		JOIN users u ON u.id=b.user_id AND u.status='active'
		JOIN workspaces w ON w.id=b.workspace_id AND w.archived
		LEFT JOIN users a ON a.id=w.archived_by
		WHERE b.user_id=$1 AND b.role='operator' AND ($2='' OR w.id=$2)
		ORDER BY lower(w.name),w.id`, userID, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []store.ArchivedWorkspace
	for rows.Next() {
		var item store.ArchivedWorkspace
		if err := rows.Scan(&item.ID, &item.Name, &item.ArchivedAt, &item.ArchivedBy, &item.ArchivedByName); err != nil {
			return nil, err
		}
		item.ArchivedAt = item.ArchivedAt.UTC()
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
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
	return archivedOperatorRows(ctx, s.boundary, userID, "")
}

// WorkspaceArchived implements store.WorkspaceArchiveStore.
func (s *Store) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceArchived")
	var archived bool
	err := s.boundary.QueryRow(ctx, `SELECT archived FROM workspaces WHERE id=$1`, id).Scan(&archived)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, store.WorkspaceArchiveNotFound(id)
	}
	return archived, err
}

// WorkspaceArchivePreview implements store.WorkspaceArchiveStore. One
// statement reads the state and both counts, so they come from one snapshot,
// and one clock reading decides every claim.
func (s *Store) WorkspaceArchivePreview(ctx context.Context, id string) (store.WorkspaceArchivePreview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceArchivePreview")
	var preview store.WorkspaceArchivePreview
	err := s.boundary.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM tasks WHERE workspace_id=w.id AND state NOT IN ($2,$3)),
		(SELECT count(*) FROM work_orders WHERE workspace_id=w.id AND `+store.LiveClaimSQL("$4")+`)
		FROM workspaces w WHERE w.id=$1 AND NOT w.archived`,
		id, string(core.TaskMerged), string(core.TaskClosed), store.WorkspaceArchiveNow(ctx)).
		Scan(&preview.UnfinishedTasks, &preview.LiveClaims)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WorkspaceArchivePreview{}, store.WorkspaceArchiveNotFound(id)
	}
	if err != nil {
		return store.WorkspaceArchivePreview{}, err
	}
	return preview, nil
}

// WorkspaceRunStates implements store.WorkspaceArchiveStore. One statement
// reads the states and the counts, so they come from one snapshot.
func (s *Store) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WorkspaceRunStates")
	workspaces, events, args := "", "", []any{store.WorkspaceRestoredEvent}
	if len(ids) > 0 {
		workspaces, events, args = " WHERE w.id=ANY($2)", " AND workspace_id=ANY($2)", append(args, ids)
	}
	rows, err := s.boundary.Query(ctx, `SELECT w.id,w.archived,COALESCE(r.restores,0)
		FROM workspaces w
		LEFT JOIN (SELECT workspace_id,count(*) AS restores FROM events
			WHERE task_id IS NULL AND kind=$1`+events+` GROUP BY workspace_id) r ON r.workspace_id=w.id`+workspaces, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]store.WorkspaceRunState{}
	for rows.Next() {
		var id string
		var state store.WorkspaceRunState
		if err := rows.Scan(&id, &state.Archived, &state.Restores); err != nil {
			return nil, err
		}
		states[id] = state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return states, nil
}
