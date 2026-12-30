package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.DecisionModeStore = (*Store)(nil)

// Each statement reads the target's row and every level in one snapshot. A
// target of another workspace gives no row.
var decisionModeSelects = map[store.DecisionModeScope]string{
	store.DecisionModeWorkspace: `SELECT NULL::text, NULL::text, wm.mode FROM workspaces w
LEFT JOIN decision_modes wm ON wm.workspace_id=w.id AND wm.scope_kind='workspace' AND wm.scope_id=w.id
WHERE w.id=$1 AND w.id=$2`,
	store.DecisionModeCrate: `SELECT NULL::text, cm.mode, wm.mode FROM crates c
LEFT JOIN decision_modes cm ON cm.workspace_id=c.workspace_id AND cm.scope_kind='crate' AND cm.scope_id=c.id
LEFT JOIN decision_modes wm ON wm.workspace_id=c.workspace_id AND wm.scope_kind='workspace' AND wm.scope_id=c.workspace_id
WHERE c.workspace_id=$1 AND c.id=$2`,
	store.DecisionModeTask: `SELECT tm.mode, cm.mode, wm.mode FROM tasks t
LEFT JOIN decision_modes tm ON tm.workspace_id=t.workspace_id AND tm.scope_kind='task' AND tm.scope_id=t.id
LEFT JOIN decision_modes cm ON cm.workspace_id=t.workspace_id AND cm.scope_kind='crate' AND cm.scope_id=t.crate_id
LEFT JOIN decision_modes wm ON wm.workspace_id=t.workspace_id AND wm.scope_kind='workspace' AND wm.scope_id=t.workspace_id
WHERE t.workspace_id=$1 AND t.id=$2`,
}

const (
	// decisionModeReserve creates the level's row when it is absent, so two
	// first writers queue on one row lock. A rolled back write removes it.
	decisionModeReserve = `INSERT INTO decision_modes (workspace_id, scope_kind, scope_id) VALUES ($1, $2, $3) ON CONFLICT (workspace_id, scope_kind, scope_id) DO NOTHING`
	decisionModeLock    = `SELECT mode FROM decision_modes WHERE workspace_id=$1 AND scope_kind=$2 AND scope_id=$3 FOR UPDATE`
	decisionModeUpdate  = `UPDATE decision_modes SET mode=$4 WHERE workspace_id=$1 AND scope_kind=$2 AND scope_id=$3`
)

type decisionModeReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// decisionModesTx reads the stored levels through the store or through the
// caller's transaction.
func decisionModesTx(ctx context.Context, from decisionModeReader, workspaceID string, target store.DecisionModeTarget) (core.DecisionModes, error) {
	if err := store.CheckDecisionModeTarget(workspaceID, target); err != nil {
		return core.DecisionModes{}, err
	}
	var task, crate, workspace pgtype.Text
	if err := from.QueryRow(ctx, decisionModeSelects[target.Scope], workspaceID, target.ID).Scan(&task, &crate, &workspace); err != nil {
		return core.DecisionModes{}, notFound(err, "%s %s", target.Scope, target.ID)
	}
	return core.DecisionModes{Task: core.DecisionMode(task.String), Crate: core.DecisionMode(crate.String), Workspace: core.DecisionMode(workspace.String)}, nil
}

// GetDecisionMode implements store.DecisionModeStore.
func (s *Store) GetDecisionMode(ctx context.Context, target store.DecisionModeTarget) (store.DecisionModeSetting, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetDecisionMode")
	modes, err := decisionModesTx(ctx, s.boundary, workspace(ctx), target)
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	return store.ProjectDecisionMode(target.Scope, modes), nil
}

// TaskDecisionModes implements store.DecisionModeStore.
func (s *Store) TaskDecisionModes(ctx context.Context, taskID string) (core.DecisionModes, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "TaskDecisionModes")
	return decisionModesTx(ctx, s.boundary, workspace(ctx), store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: taskID})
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
	workspaceID := workspace(ctx)
	if err := store.CheckDecisionModeWrite(actor, workspaceID, target, mode); err != nil {
		return store.DecisionModeSetting{}, err
	}
	var saved store.DecisionModeSetting
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if target.Scope == store.DecisionModeTask {
			if err := lockTaskOperationTx(ctx, tx, workspaceID, target.ID); err != nil {
				return err
			}
		}
		if err := lockTaskOperationTx(ctx, tx, workspaceID, store.DecisionPolicyLockKey); err != nil {
			return err
		}
		if _, err := decisionModesTx(ctx, tx, workspaceID, target); err != nil {
			return err
		}
		if err := lockDecisionPolicyTx(ctx, tx); err != nil {
			return err
		}
		if err := s.writeDecisionModeTx(ctx, tx, q, target, mode); err != nil {
			return err
		}
		modes, err := decisionModesTx(ctx, tx, workspaceID, target)
		saved = store.ProjectDecisionMode(target.Scope, modes)
		return err
	})
	if err != nil {
		return store.DecisionModeSetting{}, err
	}
	return saved, nil
}

// writeDecisionModeTx stores a level's own choice with its event. The caller
// holds the policy locks and has checked the target.
func (s *Store) writeDecisionModeTx(ctx context.Context, tx pgx.Tx, q *db.Queries, target store.DecisionModeTarget, mode core.DecisionMode) error {
	workspaceID := workspace(ctx)
	if _, err := tx.Exec(ctx, decisionModeReserve, workspaceID, string(target.Scope), target.ID); err != nil {
		return err
	}
	var stored pgtype.Text
	if err := tx.QueryRow(ctx, decisionModeLock, workspaceID, string(target.Scope), target.ID).Scan(&stored); err != nil {
		return err
	}
	if old := core.DecisionMode(stored.String); old != mode {
		if _, err := tx.Exec(ctx, decisionModeUpdate, workspaceID, string(target.Scope), target.ID, nullableText(string(mode))); err != nil {
			return err
		}
		event := store.DecisionModeEvent(target, old, mode)
		insert := insertWorkspaceEvent
		if event.TaskID != "" {
			insert = insertEvent
		}
		if err := insert(ctx, q, event); err != nil {
			return err
		}
		if err := store.RequireNarrowedConfirmations(ctx, &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, ""); err != nil {
			return err
		}
	}
	return nil
}
