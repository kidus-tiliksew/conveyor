package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.WorkOrderTokenStore = (*Store)(nil)

const workOrderTokenColumns = `token_id, workspace_id, work_order_id, issuer_user_id, COALESCE(attempt_id,''), issued_at, expires_at, revoked_at`

func scanWorkOrderToken(row interface{ Scan(...any) error }) (store.WorkOrderToken, error) {
	var token store.WorkOrderToken
	var revoked sql.NullTime
	if err := row.Scan(&token.ID, &token.WorkspaceID, &token.WorkOrderID, &token.IssuerUserID, &token.AttemptID, &token.IssuedAt, &token.ExpiresAt, &revoked); err != nil {
		return store.WorkOrderToken{}, err
	}
	token.IssuedAt, token.ExpiresAt = token.IssuedAt.UTC(), token.ExpiresAt.UTC()
	if revoked.Valid {
		token.RevokedAt = revoked.Time.UTC()
	}
	return token, nil
}

// IssueWorkOrderToken implements store.WorkOrderTokenStore. The issue runs
// under the order's task lock, which every claim of the order also takes, so
// an issue and a claim commit one after the other.
func (s *Store) IssueWorkOrderToken(ctx context.Context, issue store.WorkOrderTokenIssue) (store.IssuedWorkOrderToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "IssueWorkOrderToken")
	workspaceID, err := store.CheckWorkOrderTokenIssue(ctx, issue)
	if err != nil {
		return store.IssuedWorkOrderToken{}, err
	}
	id, secret, digest, err := store.NewWorkOrderTokenMaterial()
	if err != nil {
		return store.IssuedWorkOrderToken{}, err
	}
	var issued store.IssuedWorkOrderToken
	err = s.orderTx(ctx, issue.WorkOrderID, func(tx *sql.Tx, order core.WorkOrder) error {
		// The account status claim orders this issue with a deactivation, so
		// a deactivation that commits first is seen here, and one that
		// commits later revokes this token.
		if err := awaitAccountStatus(ctx, tx, issue.IssuerUserID); err != nil {
			return err
		}
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM users WHERE id=?`, issue.IssuerUserID).Scan(&status); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrWorkOrderTokenIneligible
			}
			return err
		}
		if status != store.AccountActive {
			return store.ErrWorkOrderTokenIneligible
		}
		now := store.WorkOrderTokenNow()
		attemptID, expiresAt, err := store.PlanWorkOrderTokenIssue(order, issue.IssuerUserID, issue.TTL, now)
		if err != nil {
			return err
		}
		token := store.WorkOrderToken{
			ID: id, WorkspaceID: workspaceID, WorkOrderID: order.ID, IssuerUserID: issue.IssuerUserID,
			AttemptID: attemptID, IssuedAt: now, ExpiresAt: expiresAt,
		}
		if _, err := backendExec(ctx, tx, `INSERT INTO work_order_tokens (token_hash, token_id, workspace_id, work_order_id, issuer_user_id, issued_at, expires_at, attempt_id)
			VALUES (?,?,?,?,?,?,?,NULLIF(?,''))`,
			digest, token.ID, token.WorkspaceID, token.WorkOrderID, token.IssuerUserID, token.IssuedAt, token.ExpiresAt, token.AttemptID); err != nil {
			return fmt.Errorf("insert work order token: %w", err)
		}
		issued = store.IssuedWorkOrderToken{Token: token, Secret: secret}
		return nil
	})
	if err != nil {
		return store.IssuedWorkOrderToken{}, err
	}
	return issued, nil
}

// ResolveWorkOrderToken implements store.WorkOrderTokenStore. The token and
// its issuer's status come from one statement, keyed by the digest.
func (s *Store) ResolveWorkOrderToken(ctx context.Context, secret string) (store.WorkOrderToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ResolveWorkOrderToken")
	if !store.WellFormedWorkOrderToken(secret) {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	token, err := scanWorkOrderToken(backendRow(ctx, s.db, `SELECT t.token_id, t.workspace_id, t.work_order_id, t.issuer_user_id, COALESCE(t.attempt_id,''), t.issued_at, t.expires_at, t.revoked_at
		FROM work_order_tokens t JOIN users u ON u.id=t.issuer_user_id
		WHERE t.token_hash=? AND u.status=?`, store.WorkOrderTokenDigest(secret), store.AccountActive))
	if errors.Is(err, sql.ErrNoRows) {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	if err != nil {
		return store.WorkOrderToken{}, err
	}
	if !store.WorkOrderTokenUsable(token, time.Now()) {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	return token, nil
}

// RevokeWorkOrderToken implements store.WorkOrderTokenStore.
func (s *Store) RevokeWorkOrderToken(ctx context.Context, workOrderID, tokenID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkOrderToken")
	workspaceID := documentWorkspace(ctx)
	if strings.TrimSpace(workspaceID) == "" {
		return store.ErrWorkspaceRequired
	}
	var count int
	if err := backendRow(ctx, s.db, `SELECT COUNT(*) FROM work_order_tokens WHERE workspace_id=? AND work_order_id=? AND token_id=?`, workspaceID, workOrderID, tokenID).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("work order token: %w", store.ErrNotFound)
	}
	if _, err := backendExec(ctx, s.db, `UPDATE work_order_tokens SET revoked_at=? WHERE workspace_id=? AND work_order_id=? AND token_id=? AND revoked_at IS NULL`,
		time.Now().UTC(), workspaceID, workOrderID, tokenID); err != nil {
		return err
	}
	return nil
}

// checkClaimWorkOrderTokenTx runs in the claim's transaction under the
// order's task lock. A claim that a token authenticates needs that token
// still unbound and usable, and the token row stays locked until the claim
// commits.
func checkClaimWorkOrderTokenTx(ctx context.Context, tx *sql.Tx, workspaceID string, order core.WorkOrder, claim core.WorkOrderClaim) error {
	if claim.WorkOrderTokenID == "" {
		return nil
	}
	token, err := scanWorkOrderToken(tx.QueryRowContext(ctx, `SELECT `+workOrderTokenColumns+` FROM work_order_tokens
		WHERE workspace_id=? AND work_order_id=? AND token_id=? FOR UPDATE`, workspaceID, order.ID, claim.WorkOrderTokenID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrWorkOrderTokenBindingLost
	}
	if err != nil {
		return translateBackendConflict(err)
	}
	// The clock is read after the row lock, so a token that expired while
	// the claim waited is refused.
	if token.AttemptID != "" || !store.WorkOrderTokenUsable(token, time.Now()) {
		return store.ErrWorkOrderTokenBindingLost
	}
	return nil
}

// bindClaimWorkOrderTokensTx binds the claim's own token to the new attempt
// and revokes every other unbound token of the order, in the claim's
// transaction.
func bindClaimWorkOrderTokensTx(ctx context.Context, tx *sql.Tx, workspaceID string, order core.WorkOrder, claim core.WorkOrderClaim, now time.Time) error {
	if claim.WorkOrderTokenID != "" {
		if _, err := backendExec(ctx, tx, `UPDATE work_order_tokens SET attempt_id=? WHERE workspace_id=? AND work_order_id=? AND token_id=? AND attempt_id IS NULL AND revoked_at IS NULL`,
			order.AttemptID, workspaceID, order.ID, claim.WorkOrderTokenID); err != nil {
			return fmt.Errorf("bind work order token: %w", err)
		}
	}
	if _, err := backendExec(ctx, tx, `UPDATE work_order_tokens SET revoked_at=? WHERE workspace_id=? AND work_order_id=? AND attempt_id IS NULL AND revoked_at IS NULL`,
		now, workspaceID, order.ID); err != nil {
		return fmt.Errorf("revoke queued work order tokens: %w", err)
	}
	return nil
}

// revokeIssuerWorkOrderTokensTx revokes every live token a person issued,
// in the account status transaction, so a reactivation restores none.
func revokeIssuerWorkOrderTokensTx(ctx context.Context, tx *sql.Tx, userID string, now time.Time) error {
	if _, err := backendExec(ctx, tx, `UPDATE work_order_tokens SET revoked_at=? WHERE issuer_user_id=? AND revoked_at IS NULL`, now, userID); err != nil {
		return fmt.Errorf("revoke issuer work order tokens: %w", err)
	}
	return nil
}
