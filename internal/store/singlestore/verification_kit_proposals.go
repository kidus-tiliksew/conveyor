package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.VerificationKitProposalStore = (*Store)(nil)

const (
	kitProposalColumns   = `id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, proposed_by, created_at, state, decided_by, decided_at, decision_reason`
	kitProposalWorkspace = `SELECT id FROM workspaces WHERE id=?`
	// The ID is the digest of the whole proposal, so a conflict is always an
	// identical retry.
	kitProposalInsert   = `INSERT INTO verification_kit_proposals (workspace_id, id, repository, source_sha, kit_id, kit_digest, scenario, expected_result, targets, kit, proposed_by, created_at, state, decision_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', '')`
	kitProposalSelect   = `SELECT kit, ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=? AND id=?`
	kitProposalMatch    = ` FROM verification_kit_proposals WHERE workspace_id=? AND (?='' OR state=?) AND (?='' OR repository=?)`
	kitProposalCount    = `SELECT COUNT(*)` + kitProposalMatch
	kitProposalPage     = `SELECT ` + kitProposalColumns + kitProposalMatch + ` ORDER BY created_at DESC, id LIMIT ? OFFSET ?`
	kitProposalApproved = `SELECT ` + kitProposalColumns + ` FROM verification_kit_proposals WHERE workspace_id=? AND repository=? AND state='approved' AND kit_digest IN (`
	kitProposalDecide   = `UPDATE verification_kit_proposals SET state=?, decided_by=?, decided_at=?, decision_reason=? WHERE workspace_id=? AND id=? AND state='pending'`
)

// scanKitProposal reads the shared columns. kit is nil for a read that leaves
// the kit entry out.
func scanKitProposal(row interface{ Scan(...any) error }, workspaceID string, kit *string) (store.VerificationKitProposal, error) {
	p := store.VerificationKitProposal{WorkspaceID: workspaceID}
	var targets string
	var decidedAt sql.NullTime
	fields := []any{&p.ID, &p.Repository, &p.SourceSHA, &p.KitID, &p.KitDigest, &p.Scenario, &p.ExpectedResult, &targets, &p.ProposedBy, &p.CreatedAt, &p.State, &p.DecidedBy, &decidedAt, &p.DecisionReason}
	if kit != nil {
		fields = append([]any{kit}, fields...)
	}
	if err := row.Scan(fields...); err != nil {
		return store.VerificationKitProposal{}, err
	}
	if kit != nil {
		p.Kit = json.RawMessage(*kit)
	}
	p.CreatedAt = p.CreatedAt.UTC()
	if decidedAt.Valid {
		at := decidedAt.Time.UTC()
		p.DecidedAt = &at
	}
	return p, json.Unmarshal([]byte(targets), &p.Targets)
}

func scanKitProposals(rows *documentResultSet, workspaceID string) ([]store.VerificationKitProposal, error) {
	defer rows.Close()
	out := []store.VerificationKitProposal{}
	for rows.Next() {
		p, err := scanKitProposal(rows, workspaceID, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateVerificationKitProposal implements store.VerificationKitProposalStore.
func (s *Store) CreateVerificationKitProposal(ctx context.Context, in store.VerificationKitProposalInput) (store.VerificationKitProposal, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateVerificationKitProposal")
	ws, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	p, err := store.PrepareVerificationKitProposal(ctx, ws, in)
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	created := false
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var found string
		if err := tx.QueryRowContext(ctx, kitProposalWorkspace, p.WorkspaceID).Scan(&found); err != nil {
			return notFound(err, "workspace %s", p.WorkspaceID)
		}
		_, err := tx.ExecContext(ctx, kitProposalInsert, p.WorkspaceID, p.ID, p.Repository, p.SourceSHA, p.KitID, p.KitDigest, p.Scenario, p.ExpectedResult, string(core.JSONPayload(p.Targets)), string(p.Kit), p.ProposedBy, p.CreatedAt)
		if created = err == nil; isDuplicateKey(err, "PRIMARY") {
			var kit string
			p, err = scanKitProposal(tx.QueryRowContext(ctx, kitProposalSelect, p.WorkspaceID, p.ID), p.WorkspaceID, &kit)
			return err
		}
		if err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, store.VerificationKitProposalEvent(p))
	})
	if err != nil {
		return store.VerificationKitProposal{}, false, err
	}
	return p, created, nil
}

// ListVerificationKitProposals implements store.VerificationKitProposalStore.
func (s *Store) ListVerificationKitProposals(ctx context.Context, query store.VerificationKitProposalQuery) (store.VerificationKitProposalPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListVerificationKitProposals")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	query = query.Normalized()
	var page store.VerificationKitProposalPage
	if err := backendRow(ctx, s.db, kitProposalCount, workspaceID, string(query.State), string(query.State), query.Repository, query.Repository).Scan(&page.Total); err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	rows, err := backendRows(ctx, s.db, kitProposalPage, workspaceID, string(query.State), string(query.State), query.Repository, query.Repository, query.Limit, query.Offset)
	if err != nil {
		return store.VerificationKitProposalPage{}, err
	}
	page.Items, err = scanKitProposals(rows, workspaceID)
	return page, err
}

// GetVerificationKitProposal implements store.VerificationKitProposalStore.
func (s *Store) GetVerificationKitProposal(ctx context.Context, id string) (store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetVerificationKitProposal")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	var kit string
	p, err := scanKitProposal(backendRow(ctx, s.db, kitProposalSelect, workspaceID, id), workspaceID, &kit)
	if err != nil {
		return store.VerificationKitProposal{}, notFound(err, "verification kit proposal %s", id)
	}
	return p, nil
}

// DecideVerificationKitProposal implements store.VerificationKitProposalStore.
// The row lock orders two decisions, so the second one reads the first.
func (s *Store) DecideVerificationKitProposal(ctx context.Context, decision store.VerificationKitDecision) (store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "DecideVerificationKitProposal")
	actor, err := store.PrepareVerificationKitDecision(ctx, decision)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	workspaceID, err := workspace(ctx)
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	var decided store.VerificationKitProposal
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var kit string
		stored, err := scanKitProposal(tx.QueryRowContext(ctx, kitProposalSelect+` FOR UPDATE`, workspaceID, decision.ProposalID), workspaceID, &kit)
		if err != nil {
			return notFound(err, "verification kit proposal %s", decision.ProposalID)
		}
		var changed bool
		if decided, changed, err = stored.Decide(actor, decision); err != nil || !changed {
			return err
		}
		updated, err := tx.ExecContext(ctx, kitProposalDecide, string(decided.State), decided.DecidedBy, *decided.DecidedAt, decided.DecisionReason, workspaceID, decided.ID)
		if err != nil {
			return err
		}
		if changed, err := updated.RowsAffected(); err != nil {
			return err
		} else if changed != 1 {
			return store.ErrVerificationKitProposalDecided
		}
		return insertWorkspaceEvent(ctx, tx, store.VerificationKitProposalEvent(decided))
	})
	if err != nil {
		return store.VerificationKitProposal{}, err
	}
	return decided, nil
}

// ApprovedVerificationKits implements store.VerificationKitProposalStore.
func (s *Store) ApprovedVerificationKits(ctx context.Context, repository string, kits []store.VerificationKitRef) (map[store.VerificationKitRef]store.VerificationKitProposal, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApprovedVerificationKits")
	workspaceID, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	digests := store.VerificationKitDigests(kits)
	if len(digests) == 0 {
		return map[store.VerificationKitRef]store.VerificationKitProposal{}, nil
	}
	placeholders, listed := feedbackList(digests)
	rows, err := backendRows(ctx, s.db, kitProposalApproved+placeholders+`)`, append([]any{workspaceID, repository}, listed...)...)
	if err != nil {
		return nil, err
	}
	approved, err := scanKitProposals(rows, workspaceID)
	if err != nil {
		return nil, err
	}
	return store.LatestVerificationKitApprovals(kits, approved), nil
}
