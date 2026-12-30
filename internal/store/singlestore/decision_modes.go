package singlestore

import (
	"context"
	"database/sql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.DecisionModeStore = (*Store)(nil)

// Each statement reads the target's row and every level in one snapshot. A
// target of another workspace gives no row.
var decisionModeSelects = map[store.DecisionModeScope]string{
	store.DecisionModeWorkspace: `SELECT NULL, NULL, wm.mode FROM workspaces w
LEFT JOIN decision_modes wm ON wm.workspace_id=w.id AND wm.scope_kind='workspace' AND wm.scope_id=w.id
WHERE w.id=? AND w.id=?`,
	store.DecisionModeCrate: `SELECT NULL, cm.mode, wm.mode FROM crates c
LEFT JOIN decision_modes cm ON cm.workspace_id=c.workspace_id AND cm.scope_kind='crate' AND cm.scope_id=c.id
LEFT JOIN decision_modes wm ON wm.workspace_id=c.workspace_id AND wm.scope_kind='workspace' AND wm.scope_id=c.workspace_id
WHERE c.workspace_id=? AND c.id=?`,
	store.DecisionModeTask: `SELECT tm.mode, cm.mode, wm.mode FROM tasks t
LEFT JOIN decision_modes tm ON tm.workspace_id=t.workspace_id AND tm.scope_kind='task' AND tm.scope_id=t.id
LEFT JOIN decision_modes cm ON cm.workspace_id=t.workspace_id AND cm.scope_kind='crate' AND cm.scope_id=t.crate_id
LEFT JOIN decision_modes wm ON wm.workspace_id=t.workspace_id AND wm.scope_kind='workspace' AND wm.scope_id=t.workspace_id
WHERE t.workspace_id=? AND t.id=?`,
}

const (
	// decisionModeReserve creates the level's row when it is absent, so two
	// first writers queue on one row lock. The lock and the value share one
	// row, so the next holder reads the previous holder's committed value. A
	// rolled back write removes the row again.
	decisionModeReserve = `INSERT INTO decision_modes (workspace_id, scope_kind, scope_id) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE scope_id=scope_id`
	decisionModeLock    = `SELECT mode FROM decision_modes WHERE workspace_id=? AND scope_kind=? AND scope_id=? FOR UPDATE`
	decisionModeUpdate  = `UPDATE decision_modes SET mode=? WHERE workspace_id=? AND scope_kind=? AND scope_id=?`
)

func scanDecisionModes(row interface{ Scan(...any) error }, target store.DecisionModeTarget) (core.DecisionModes, error) {
	var task, crate, workspace sql.NullString
	if err := row.Scan(&task, &crate, &workspace); err != nil {
		return core.DecisionModes{}, notFound(err, "%s %s", target.Scope, target.ID)
	}
	return core.DecisionModes{Task: core.DecisionMode(task.String), Crate: core.DecisionMode(crate.String), Workspace: core.DecisionMode(workspace.String)}, nil
}

func (s *Store) readDecisionModes(ctx context.Context, target store.DecisionModeTarget) (core.DecisionModes, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return core.DecisionModes{}, err
	}
	if err := store.CheckDecisionModeTarget(ws, target); err != nil {
		return core.DecisionModes{}, err
	}
	return scanDecisionModes(backendRow(ctx, s.db, decisionModeSelects[target.Scope], ws, target.ID), target)
}

// GetDecisionMode implements store.DecisionModeStore.
func (s *Store) GetDecisionMode(ctx context.Context, target store.DecisionModeTarget) (store.DecisionModeSetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDecisionMode")
	modes, err := s.readDecisionModes(ctx, target)
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	return store.ProjectDecisionMode(target.Scope, modes), nil
}

// TaskDecisionModes implements store.DecisionModeStore.
func (s *Store) TaskDecisionModes(ctx context.Context, taskID string) (core.DecisionModes, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "TaskDecisionModes")
	return s.readDecisionModes(ctx, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: taskID})
}

// SetDecisionMode implements store.DecisionModeStore. A task's write takes the
// task operation lock before the setting row, the order every task command
// uses.
func (s *Store) SetDecisionMode(ctx context.Context, target store.DecisionModeTarget, mode core.DecisionMode) (store.DecisionModeSetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetDecisionMode")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	if err := store.CheckDecisionModeWrite(actor, ws, target, mode); err != nil {
		return store.DecisionModeSetting{}, err
	}
	var saved store.DecisionModeSetting
	write := func(tx *sql.Tx) error {
		read := func() (core.DecisionModes, error) {
			return scanDecisionModes(tx.QueryRowContext(ctx, decisionModeSelects[target.Scope], ws, target.ID), target)
		}
		if _, err := read(); err != nil {
			return err
		}
		if err := s.lockDecisionPolicyChangeTx(ctx, tx); err != nil {
			return err
		}
		if err := writeDecisionModeTx(ctx, tx, target, mode); err != nil {
			return err
		}
		modes, err := read()
		saved = store.ProjectDecisionMode(target.Scope, modes)
		return err
	}
	if target.Scope == store.DecisionModeTask {
		err = s.taskTx(ctx, target.ID, write)
	} else {
		err = s.withTx(ctx, write)
	}
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	return saved, nil
}

// writeDecisionModeTx stores a level's own choice with its event. The caller
// holds the policy locks and has checked the target.
func writeDecisionModeTx(ctx context.Context, tx *sql.Tx, target store.DecisionModeTarget, mode core.DecisionMode) error {
	ws := documentWorkspace(ctx)
	if _, err := tx.ExecContext(ctx, decisionModeReserve, ws, string(target.Scope), target.ID); err != nil {
		return err
	}
	var stored sql.NullString
	if err := tx.QueryRowContext(ctx, decisionModeLock, ws, string(target.Scope), target.ID).Scan(&stored); err != nil {
		return err
	}
	if old := core.DecisionMode(stored.String); old != mode {
		if _, err := tx.ExecContext(ctx, decisionModeUpdate, nullString(string(mode)), ws, string(target.Scope), target.ID); err != nil {
			return err
		}
		event := store.DecisionModeEvent(target, old, mode)
		insert := insertWorkspaceEvent
		if event.TaskID != "" {
			insert = taskEvent
		}
		if err := insert(ctx, tx, event); err != nil {
			return err
		}
		if err := store.RequireNarrowedConfirmations(ctx, &decisionRows{ctx: ctx, tx: tx}, ""); err != nil {
			return err
		}
	}
	return nil
}
