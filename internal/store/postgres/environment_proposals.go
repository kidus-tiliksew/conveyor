package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.EnvironmentProposalStore = (*Store)(nil)

const (
	environmentProposalSelect = `SELECT id, kind, COALESCE(environment_id, ''), payload::text, request_digest, target_digest, proposed_by, created_at, state, decided_by, decided_at, decision_reason, result_environment_id, result_key_id FROM environment_proposals`
	environmentProposalMatch  = ` WHERE workspace_id=$1 AND ($2='' OR state=$2)`
)

func scanEnvironmentProposal(row pgx.Row, workspaceID string) (store.EnvironmentProposal, error) {
	p := store.EnvironmentProposal{WorkspaceID: workspaceID}
	var payload string
	err := row.Scan(&p.ID, &p.Kind, &p.EnvironmentID, &payload, &p.RequestDigest, &p.TargetDigest, &p.ProposedBy, &p.CreatedAt, &p.State, &p.DecidedBy, &p.DecidedAt, &p.DecisionReason, &p.ResultEnvironmentID, &p.ResultKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.EnvironmentProposal{}, store.ErrEnvironmentProposalNotFound
	}
	if err != nil {
		return store.EnvironmentProposal{}, err
	}
	p.CreatedAt = store.EnvironmentTime(p.CreatedAt)
	if p.DecidedAt != nil {
		at := store.EnvironmentTime(*p.DecidedAt)
		p.DecidedAt = &at
	}
	return p, p.ReadEnvironmentProposalPayload([]byte(payload))
}

// environmentProposalView reads what a proposal is checked against. The caller
// holds the workspace lock.
func environmentProposalView(ctx context.Context, tx pgx.Tx, p store.EnvironmentProposal, repositories map[string]bool) (store.EnvironmentProposalView, error) {
	environments, err := queryEnvironments(ctx, tx, p.WorkspaceID, store.EnvironmentListQuery{})
	if err != nil {
		return store.EnvironmentProposalView{}, err
	}
	view := store.EnvironmentProposalView{Environments: environments, Repositories: repositories}
	if p.EnvironmentID != "" {
		keys, err := queryEnvironmentKeys(ctx, tx, p.WorkspaceID, p.EnvironmentID)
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
	prepared, err := store.PrepareEnvironmentProposal(ctx, workspace(ctx), in)
	if err != nil {
		return store.EnvironmentProposal{}, false, err
	}
	var p store.EnvironmentProposal
	created := false
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		repositories, err := lockEnvironmentWorkspace(ctx, tx, prepared.WorkspaceID)
		if err != nil {
			return err
		}
		stored, err := scanEnvironmentProposal(tx.QueryRow(ctx, environmentProposalSelect+` WHERE workspace_id=$1 AND id=$2`, prepared.WorkspaceID, prepared.ID), prepared.WorkspaceID)
		if err == nil {
			p, err = prepared.Repeat(stored)
			return err
		}
		if !errors.Is(err, store.ErrEnvironmentProposalNotFound) {
			return err
		}
		view, err := environmentProposalView(ctx, tx, prepared, repositories)
		if err != nil {
			return err
		}
		if p, err = prepared.Pin(view); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO environment_proposals (workspace_id, id, kind, environment_id, payload, request_digest, target_digest, proposed_by, created_at, state) VALUES ($1, $2, $3, NULLIF($4, ''), $5::text::jsonb, $6, $7, $8, $9, 'pending')`,
			p.WorkspaceID, p.ID, string(p.Kind), p.EnvironmentID, string(core.JSONPayload(p.Payload)), p.RequestDigest, p.TargetDigest, p.ProposedBy, p.CreatedAt); err != nil {
			return err
		}
		created = true
		return insertWorkspaceEvent(ctx, q, store.EnvironmentProposalEvent(p))
	})
	if err != nil {
		return store.EnvironmentProposal{}, false, err
	}
	return p, created, nil
}

// ListEnvironmentProposals implements store.EnvironmentProposalStore.
func (s *Store) ListEnvironmentProposals(ctx context.Context, query store.EnvironmentProposalQuery) (store.EnvironmentProposalPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListEnvironmentProposals")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.EnvironmentProposalPage{}, store.ErrWorkspaceRequired
	}
	query = query.Normalized()
	page := store.EnvironmentProposalPage{Items: []store.EnvironmentProposal{}}
	if err := s.boundary.QueryRow(ctx, `SELECT COUNT(*) FROM environment_proposals`+environmentProposalMatch, workspaceID, string(query.State)).Scan(&page.Total); err != nil {
		return store.EnvironmentProposalPage{}, err
	}
	rows, err := s.boundary.Query(ctx, environmentProposalSelect+environmentProposalMatch+` ORDER BY created_at DESC, id LIMIT $3 OFFSET $4`, workspaceID, string(query.State), query.Limit, query.Offset)
	if err != nil {
		return store.EnvironmentProposalPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		p, err := scanEnvironmentProposal(rows, workspaceID)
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
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.EnvironmentProposal{}, store.ErrWorkspaceRequired
	}
	return scanEnvironmentProposal(s.boundary.QueryRow(ctx, environmentProposalSelect+` WHERE workspace_id=$1 AND id=$2`, workspaceID, id), workspaceID)
}

// DecideEnvironmentProposal implements store.EnvironmentProposalStore. The
// workspace lock orders two decisions, so the second one reads the first.
func (s *Store) DecideEnvironmentProposal(ctx context.Context, decision store.EnvironmentProposalDecision) (store.EnvironmentProposalOutcome, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DecideEnvironmentProposal")
	actor, decision, err := store.PrepareEnvironmentProposalDecision(ctx, decision)
	if err != nil {
		return store.EnvironmentProposalOutcome{}, err
	}
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.EnvironmentProposalOutcome{}, store.ErrWorkspaceRequired
	}
	var outcome store.EnvironmentProposalOutcome
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		repositories, err := lockEnvironmentWorkspace(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		stored, err := scanEnvironmentProposal(tx.QueryRow(ctx, environmentProposalSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, decision.ProposalID), workspaceID)
		if err != nil {
			return err
		}
		view, err := environmentProposalView(ctx, tx, stored, repositories)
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
				return createEnvironmentTx(ctx, tx, q, actor, workspaceID, input, repositories)
			},
			Update: func(id string, patch store.EnvironmentPatch) error {
				_, err := updateEnvironmentTx(ctx, tx, q, actor, workspaceID, id, patch, repositories)
				return err
			},
			Issue: func(id, label string) (store.IssuedEnvironmentKey, error) {
				return issueEnvironmentKeyTx(ctx, tx, q, actor, workspaceID, id, label)
			},
			Revoke: func(id, keyID string) error {
				return revokeEnvironmentKeyTx(ctx, tx, q, actor, workspaceID, id, keyID)
			},
		}); err != nil {
			return err
		}
		updated, err := tx.Exec(ctx, `UPDATE environment_proposals SET state=$3, decided_by=$4, decided_at=$5, decision_reason=$6, result_environment_id=$7, result_key_id=$8 WHERE workspace_id=$1 AND id=$2 AND state='pending'`,
			workspaceID, outcome.ID, string(outcome.State), outcome.DecidedBy, *outcome.DecidedAt, outcome.DecisionReason, outcome.ResultEnvironmentID, outcome.ResultKeyID)
		if err != nil {
			return err
		}
		if updated.RowsAffected() != 1 {
			return store.ErrEnvironmentProposalDecided
		}
		return insertWorkspaceEvent(ctx, q, store.EnvironmentProposalEvent(outcome.EnvironmentProposal))
	})
	if err != nil {
		return store.EnvironmentProposalOutcome{}, err
	}
	return outcome, nil
}
