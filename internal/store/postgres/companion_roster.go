package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// ReplaceCompanionRoster implements store.CompanionStore. Under the
// workspace lock it checks every handle against the other active
// connections before it deletes anything, so a conflict rolls back with the
// previous roster, its claims, and the audit log unchanged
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
	names, summaries, admins := make([]string, 0, len(roster)), make([]string, 0, len(roster)), make([]bool, 0, len(roster))
	for _, agent := range roster {
		names, summaries, admins = append(names, agent.DisplayName), append(summaries, agent.RoleSummary), append(admins, agent.IsAdmin)
	}
	var result []store.CompanionAgent
	err = s.companionTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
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
		var held string
		err = tx.QueryRow(ctx, db.CompanionHandleHolders, workspaceID, handles, companionID).Scan(&held)
		if err == nil {
			return store.ErrCompanionHandleConflict
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		for _, statement := range []string{db.DeleteCompanionActiveHandles, db.DeleteCompanionRoster} {
			if _, err := tx.Exec(ctx, statement, workspaceID, companionID); err != nil {
				return err
			}
		}
		if len(roster) > 0 {
			if _, err := tx.Exec(ctx, db.InsertCompanionActiveHandles, workspaceID, companionID, handles); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, db.InsertCompanionRoster, workspaceID, companionID, handles, names, summaries, admins); err != nil {
				return err
			}
		}
		if err := bumpCompanionRevisionTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		if err := insertCompanionAudit(ctx, q, workspaceID, store.CompanionRosterSyncedEvent, time.Now(), store.CompanionEventAudit{CompanionID: companionID, Handles: handles}); err != nil {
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

func scanCompanionAgents(rows pgx.Rows) ([]store.CompanionAgent, error) {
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
	rows, err := s.boundary.Query(ctx, db.ListCompanionAgents, workspaceID)
	if err != nil {
		return nil, err
	}
	return scanCompanionAgents(rows)
}

// GetCompanionAgent implements store.CompanionStore.
func (s *Store) GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (store.CompanionAgent, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetCompanionAgent")
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	rows, err := s.boundary.Query(ctx, db.GetCompanionAgent, workspaceID, companionID, handle)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	agents, err := scanCompanionAgents(rows)
	if err != nil {
		return store.CompanionAgent{}, err
	}
	if len(agents) != 1 {
		return store.CompanionAgent{}, fmt.Errorf("%w: companion agent", store.ErrNotFound)
	}
	return agents[0], nil
}
