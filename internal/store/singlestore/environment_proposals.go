package singlestore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.EnvironmentProposalStore = (*Store)(nil)

// environmentProposalsMigrationVersion adds the columns that the comment of
// migration 0087_environment_proposals.sql names.
const environmentProposalsMigrationVersion = 87

var environmentPreviewColumns = []nullableColumn{
	{"environments", "preview_url", "LONGTEXT NULL"},
	{"environments", "auto_fix_enabled", "BOOLEAN NOT NULL DEFAULT false"},
}

const (
	environmentProposalSelect = `SELECT id,kind,COALESCE(environment_id,''),payload,request_digest,target_digest,proposed_by,created_at,state,decided_by,decided_at,decision_reason,result_environment_id,result_key_id FROM environment_proposals`
	environmentProposalMatch  = ` WHERE workspace_id=? AND (?='' OR state=?)`
)

func scanEnvironmentProposal(row interface{ Scan(...any) error }, workspaceID string) (store.EnvironmentProposal, error) {
	p := store.EnvironmentProposal{WorkspaceID: workspaceID}
	var payload string
	var decidedAt sql.NullTime
	err := row.Scan(&p.ID, &p.Kind, &p.EnvironmentID, &payload, &p.RequestDigest, &p.TargetDigest, &p.ProposedBy, &p.CreatedAt, &p.State, &p.DecidedBy, &decidedAt, &p.DecisionReason, &p.ResultEnvironmentID, &p.ResultKeyID)
	if errors.Is(err, sql.ErrNoRows) {
		return store.EnvironmentProposal{}, store.ErrEnvironmentProposalNotFound
	}
	if err != nil {
		return store.EnvironmentProposal{}, err
	}
	p.CreatedAt = store.EnvironmentTime(p.CreatedAt)
	if decidedAt.Valid {
		at := store.EnvironmentTime(decidedAt.Time)
		p.DecidedAt = &at
	}
	return p, p.ReadEnvironmentProposalPayload([]byte(payload))
}

// environmentProposalView reads what a proposal is checked against. The caller
// holds the workspace claim.
func environmentProposalView(ctx context.Context, tx *sql.Tx, p store.EnvironmentProposal) (store.EnvironmentProposalView, error) {
	repositories, err := environmentRepositoriesTx(ctx, tx, p.WorkspaceID)
	if err != nil {
		return store.EnvironmentProposalView{}, err
	}
	environments, err := environmentsTx(ctx, tx, p.WorkspaceID)
	if err != nil {
		return store.EnvironmentProposalView{}, err
	}
	view := store.EnvironmentProposalView{Environments: environments, Repositories: repositories}
	if p.EnvironmentID != "" {
		keys, err := environmentKeysTx(ctx, tx, p.WorkspaceID, p.EnvironmentID)
		if err != nil {
			return store.EnvironmentProposalView{}, err
		}
		view.Keys = keys[p.EnvironmentID]
	}
	return view, nil
}

// CreateEnvironmentProposal implements store.EnvironmentProposalStore.
func (s *Store) CreateEnvironmentProposal(ctx context.Context, in store.EnvironmentProposalInput) (store.EnvironmentProposal, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateEnvironmentProposal")
	ws, err := workspace(ctx)
	if err != nil {
		return store.EnvironmentProposal{}, false, err
	}
	prepared, err := store.PrepareEnvironmentProposal(ctx, ws, in)
	if err != nil {
		return store.EnvironmentProposal{}, false, err
	}
	var p store.EnvironmentProposal
	created := false
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimEnvironments(ctx, tx, ws)
		if err != nil {
			return err
		}
		stored, err := scanEnvironmentProposal(tx.QueryRowContext(ctx, environmentProposalSelect+` WHERE workspace_id=? AND id=?`, ws, prepared.ID), ws)
		if err == nil {
			p, err = prepared.Repeat(stored)
			return err
		}
		if !errors.Is(err, store.ErrEnvironmentProposalNotFound) {
			return err
		}
		view, err := environmentProposalView(ctx, tx, prepared)
		if err != nil {
			return err
		}
		if p, err = prepared.Pin(view); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO environment_proposals (workspace_id,id,kind,environment_id,payload,request_digest,target_digest,proposed_by,created_at,state,decision_reason,revision) VALUES (?,?,?,NULLIF(?,''),?,?,?,?,?,'pending','',?)`,
			ws, p.ID, string(p.Kind), p.EnvironmentID, string(core.JSONPayload(p.Payload)), p.RequestDigest, p.TargetDigest, p.ProposedBy, p.CreatedAt, claim.next()); err != nil {
			return err
		}
		if err := claim.record(ctx, tx, environmentProposalWitness, p.ID); err != nil {
			return err
		}
		created = true
		return insertWorkspaceEvent(ctx, tx, store.EnvironmentProposalEvent(p))
	})
	if err != nil {
		return store.EnvironmentProposal{}, false, err
	}
	return p, created, nil
}

// ListEnvironmentProposals implements store.EnvironmentProposalStore.
func (s *Store) ListEnvironmentProposals(ctx context.Context, query store.EnvironmentProposalQuery) (store.EnvironmentProposalPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEnvironmentProposals")
	ws, err := workspace(ctx)
	if err != nil {
		return store.EnvironmentProposalPage{}, err
	}
	query = query.Normalized()
	page := store.EnvironmentProposalPage{Items: []store.EnvironmentProposal{}}
	if err := backendRow(ctx, s.db, `SELECT COUNT(*) FROM environment_proposals`+environmentProposalMatch, ws, string(query.State), string(query.State)).Scan(&page.Total); err != nil {
		return store.EnvironmentProposalPage{}, err
	}
	rows, err := backendRows(ctx, s.db, environmentProposalSelect+environmentProposalMatch+` ORDER BY created_at DESC, id LIMIT ? OFFSET ?`, ws, string(query.State), string(query.State), query.Limit, query.Offset)
	if err != nil {
		return store.EnvironmentProposalPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanEnvironmentProposal(rows, ws)
		if err != nil {
			return store.EnvironmentProposalPage{}, err
		}
		page.Items = append(page.Items, p)
	}
	return page, rows.Err()
}

// GetEnvironmentProposal implements store.EnvironmentProposalStore.
func (s *Store) GetEnvironmentProposal(ctx context.Context, id string) (store.EnvironmentProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetEnvironmentProposal")
	ws, err := workspace(ctx)
	if err != nil {
		return store.EnvironmentProposal{}, err
	}
	return scanEnvironmentProposal(backendRow(ctx, s.db, environmentProposalSelect+` WHERE workspace_id=? AND id=?`, ws, id), ws)
}

// DecideEnvironmentProposal implements store.EnvironmentProposalStore. The
// workspace claim orders two decisions, so the second one reads the first.
func (s *Store) DecideEnvironmentProposal(ctx context.Context, decision store.EnvironmentProposalDecision) (store.EnvironmentProposalOutcome, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DecideEnvironmentProposal")
	actor, decision, err := store.PrepareEnvironmentProposalDecision(ctx, decision)
	if err != nil {
		return store.EnvironmentProposalOutcome{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.EnvironmentProposalOutcome{}, err
	}
	var outcome store.EnvironmentProposalOutcome
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		claim, err := claimEnvironments(ctx, tx, ws)
		if err != nil {
			return err
		}
		stored, err := scanEnvironmentProposal(tx.QueryRowContext(ctx, environmentProposalSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, ws, decision.ProposalID), ws)
		if err != nil {
			return err
		}
		view, err := environmentProposalView(ctx, tx, stored)
		if err != nil {
			return err
		}
		decided, changed, err := stored.Decide(actor, decision, view)
		if err != nil {
			return err
		}
		if !changed {
			outcome = store.EnvironmentProposalOutcome{EnvironmentProposal: decided}
			return nil
		}
		if outcome, err = decided.Apply(store.EnvironmentProposalEffects{
			Create: func(input store.EnvironmentInput) (store.Environment, error) {
				return createEnvironmentTx(ctx, tx, claim, actor, input)
			},
			Update: func(id string, patch store.EnvironmentPatch) error {
				_, err := updateEnvironmentTx(ctx, tx, claim, id, patch)
				return err
			},
			Issue: func(id, label string) (store.IssuedEnvironmentKey, error) {
				return issueEnvironmentKeyTx(ctx, tx, claim, actor, id, label)
			},
			Revoke: func(id, keyID string) error { return revokeEnvironmentKeyTx(ctx, tx, claim, id, keyID) },
		}); err != nil {
			return err
		}
		updated, err := tx.ExecContext(ctx, `UPDATE environment_proposals SET state=?,decided_by=?,decided_at=?,decision_reason=?,result_environment_id=?,result_key_id=?,revision=? WHERE workspace_id=? AND id=? AND state='pending'`,
			string(outcome.State), outcome.DecidedBy, *outcome.DecidedAt, outcome.DecisionReason, outcome.ResultEnvironmentID, outcome.ResultKeyID, claim.next(), ws, outcome.ID)
		if err != nil {
			return err
		}
		if count, err := updated.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return store.ErrEnvironmentProposalDecided
		}
		// The proposal row carries the same revision as every row of its effect,
		// and all of them share a shard, so it can witness them all.
		if err := claim.record(ctx, tx, environmentProposalWitness, outcome.ID); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, store.EnvironmentProposalEvent(outcome.EnvironmentProposal))
	})
	if err != nil {
		return store.EnvironmentProposalOutcome{}, err
	}
	return outcome, nil
}
