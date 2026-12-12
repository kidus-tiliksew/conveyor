package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// ReplaceCompanionRoster implements store.CompanionStore. Under the
// workspace lock it checks every handle against the other active
// connections before it deletes anything. A conflict aborts the whole
// transaction, so the previous roster, its claims, and the audit log stay
// unchanged; no savepoint or compensating write exists
// (req-companion-connections AC-3.1, AC-3.2; component-companions
// invariant 6).
func (s *Store) ReplaceCompanionRoster(ctx context.Context, workspaceID, companionID string, agents []store.CompanionAgentInput) ([]store.CompanionAgent, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReplaceCompanionRoster")
	if _, err := store.RequireActor(ctx); err != nil {
		return nil, err
	}
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return nil, err
	}
	roster, err := store.NormalizeCompanionRoster(agents)
	if err != nil {
		return nil, err
	}
	handles := store.CompanionRosterHandles(roster)
	var result []store.CompanionAgent
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, workspaceID, companionID)
		if err != nil {
			return err
		}
		if !record.Active() {
			return store.ErrCompanionUnauthorized
		}
		if len(handles) > 0 {
			args := []any{workspaceID, companionID}
			for _, handle := range handles {
				args = append(args, handle)
			}
			var held string
			err := tx.QueryRowContext(ctx, `SELECT handle FROM companion_active_handles WHERE workspace_id=? AND companion_id<>? AND handle IN (`+strings.TrimSuffix(strings.Repeat("?,", len(handles)), ",")+`) LIMIT 1`, args...).Scan(&held)
			if err == nil {
				return store.ErrCompanionHandleConflict
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for _, statement := range []string{`DELETE FROM companion_active_handles WHERE workspace_id=? AND companion_id=?`, `DELETE FROM companion_agent_roster WHERE workspace_id=? AND companion_id=?`} {
			if _, err := tx.ExecContext(ctx, statement, workspaceID, companionID); err != nil {
				return err
			}
		}
		for _, agent := range roster {
			if _, err := tx.ExecContext(ctx, `INSERT INTO companion_active_handles (workspace_id, handle, companion_id) VALUES (?, ?, ?)`, workspaceID, agent.Handle, companionID); err != nil {
				if isDuplicateKey(err, "PRIMARY") {
					return store.ErrCompanionHandleConflict
				}
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO companion_agent_roster (workspace_id, companion_id, handle, display_name, role_summary, is_admin) VALUES (?, ?, ?, ?, ?, ?)`,
				workspaceID, companionID, agent.Handle, agent.DisplayName, agent.RoleSummary, agent.IsAdmin); err != nil {
				return err
			}
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		if err := insertCompanionAudit(ctx, tx, store.CompanionRosterSyncedEvent, time.Now(), store.CompanionEventAudit{CompanionID: companionID, Handles: handles}); err != nil {
			return err
		}
		result = store.CompanionAgentsOf(record.CompanionConnection, roster)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

const companionAgentSelect = `SELECT r.companion_id, c.name, r.handle, r.display_name, r.role_summary, r.is_admin
FROM companion_agent_roster r JOIN companion_connections c ON c.workspace_id=r.workspace_id AND c.id=r.companion_id`

func collectCompanionAgents(rows companionRows) ([]store.CompanionAgent, error) {
	defer rows.Close()
	agents := []store.CompanionAgent{}
	for rows.Next() {
		var agent store.CompanionAgent
		if err := rows.Scan(&agent.CompanionID, &agent.CompanionName, &agent.Handle, &agent.DisplayName, &agent.RoleSummary, &agent.IsAdmin); err != nil {
			return nil, err
		}
		agents = append(agents, agent)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return agents, nil
}

// ListCompanionAgents implements store.CompanionStore.
func (s *Store) ListCompanionAgents(ctx context.Context, workspaceID string) ([]store.CompanionAgent, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCompanionAgents")
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	rows, err := backendRows(ctx, s.db, companionAgentSelect+` WHERE r.workspace_id=? AND c.revoked_at IS NULL ORDER BY r.handle, r.companion_id`, workspaceID)
	if err != nil {
		return nil, err
	}
	return collectCompanionAgents(rows)
}

// GetCompanionAgent implements store.CompanionStore.
func (s *Store) GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (store.CompanionAgent, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCompanionAgent")
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	rows, err := backendRows(ctx, s.db, companionAgentSelect+` WHERE r.workspace_id=? AND r.companion_id=? AND r.handle=? AND c.revoked_at IS NULL`, workspaceID, companionID, handle)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	agents, err := collectCompanionAgents(rows)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	if len(agents) != 1 {
		return store.CompanionAgent{}, fmt.Errorf("%w: companion agent", store.ErrNotFound)
	}
	return agents[0], nil
}
