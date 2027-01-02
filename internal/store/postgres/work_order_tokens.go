package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.WorkOrderTokenStore = (*Store)(nil)

const workOrderTokenColumns = `token_id, workspace_id, work_order_id, issuer_user_id, COALESCE(attempt_id,''), issued_at, expires_at, revoked_at`

func scanWorkOrderToken(row pgx.Row) (store.WorkOrderToken, error) {
	var token store.WorkOrderToken
	var revoked pgtype.Timestamptz
	if err := row.Scan(&token.ID, &token.WorkspaceID, &token.WorkOrderID, &token.IssuerUserID, &token.AttemptID, &token.IssuedAt, &token.ExpiresAt, &revoked); err != nil {
		return store.WorkOrderToken{}, err
	}
	token.IssuedAt, token.ExpiresAt = token.IssuedAt.UTC(), token.ExpiresAt.UTC()
	if revoked.Valid {
		token.RevokedAt = revoked.Time.UTC()
	}
	return token, nil
}

// IssueWorkOrderToken implements store.WorkOrderTokenStore. The order row is
// locked with FOR UPDATE, as a claim locks it, so an issue and a claim of one
// order commit one after the other.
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
	err = s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspaceID, issue.WorkOrderID))
		if err != nil {
			return notFound(err, "work order %s", issue.WorkOrderID)
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id=$1 FOR SHARE`, issue.IssuerUserID).Scan(&status); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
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
		if _, err := tx.Exec(ctx, `INSERT INTO work_order_tokens (token_id, token_hash, workspace_id, work_order_id, issuer_user_id, issued_at, expires_at, attempt_id)
			VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,''))`,
			token.ID, digest, token.WorkspaceID, token.WorkOrderID, token.IssuerUserID, token.IssuedAt, token.ExpiresAt, token.AttemptID); err != nil {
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

// workOrderTokenAuthoritySelect reads a token with its issuer's status, the
// issuer's role in a live workspace, and the order's attempts, in one
// statement. A caller appends the WHERE clause.
const workOrderTokenAuthoritySelect = `SELECT t.token_id, t.workspace_id, t.work_order_id, t.issuer_user_id, COALESCE(t.attempt_id,''), t.issued_at, t.expires_at, t.revoked_at,
		u.status=$1, COALESCE(b.role,''), COALESCE(o.attempt_id,''), COALESCE(o.last_attempt_id,'')
	FROM work_order_tokens t
	JOIN users u ON u.id=t.issuer_user_id
	LEFT JOIN workspace_role_bindings b ON b.workspace_id=t.workspace_id AND b.user_id=t.issuer_user_id
		AND EXISTS (SELECT 1 FROM workspaces live WHERE live.id=b.workspace_id AND NOT live.archived)
	LEFT JOIN work_orders o ON o.workspace_id=t.workspace_id AND o.id=t.work_order_id `

func scanWorkOrderTokenAuthority(row pgx.Row) (store.WorkOrderTokenAuthority, error) {
	var authority store.WorkOrderTokenAuthority
	var revoked pgtype.Timestamptz
	var role string
	token := &authority.Token
	if err := row.Scan(&token.ID, &token.WorkspaceID, &token.WorkOrderID, &token.IssuerUserID, &token.AttemptID, &token.IssuedAt, &token.ExpiresAt, &revoked,
		&authority.IssuerActive, &role, &authority.OrderAttemptID, &authority.OrderLastAttemptID); err != nil {
		return store.WorkOrderTokenAuthority{}, err
	}
	token.IssuedAt, token.ExpiresAt = token.IssuedAt.UTC(), token.ExpiresAt.UTC()
	if revoked.Valid {
		token.RevokedAt = revoked.Time.UTC()
	}
	authority.IssuerRole = core.WorkspaceRole(role)
	return authority, nil
}

// ResolveWorkOrderToken implements store.WorkOrderTokenStore. The token, its
// issuer, the issuer's role, and the order's attempts come from one
// statement.
func (s *Store) ResolveWorkOrderToken(ctx context.Context, secret string) (store.WorkOrderToken, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ResolveWorkOrderToken")
	if !store.WellFormedWorkOrderToken(secret) {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	authority, err := scanWorkOrderTokenAuthority(s.boundary.QueryRow(ctx, workOrderTokenAuthoritySelect+`WHERE t.token_hash=$2`, store.AccountActive, store.WorkOrderTokenDigest(secret)))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	if err != nil {
		return store.WorkOrderToken{}, err
	}
	if store.CheckWorkOrderTokenAuthority(authority, time.Now()) != nil {
		return store.WorkOrderToken{}, core.ErrInvalidCredential
	}
	return authority.Token, nil
}

// checkWorkOrderTokenInTx runs first in every transaction of a request that a
// work-order token authenticated. It reads the token again and keeps a share
// lock on its row until the transaction ends, so a revocation or an issuer's
// deactivation, which update that row, commits either before this check or
// after this transaction.
func checkWorkOrderTokenInTx(ctx context.Context, tx pgx.Tx) error {
	return checkWorkOrderTokenInTxMode(ctx, tx, true)
}

// checkWorkOrderTokenInTxMode is checkWorkOrderTokenInTx, with the share lock
// only when lock is set. A read-only transaction reads without it.
func checkWorkOrderTokenInTxMode(ctx context.Context, tx pgx.Tx, lock bool) error {
	binding, bound := store.WorkOrderTokenBindingFromContext(ctx)
	if !bound {
		return nil
	}
	query := workOrderTokenAuthoritySelect + `WHERE t.token_id=$2 AND t.workspace_id=$3 AND t.work_order_id=$4`
	if lock {
		query += ` FOR SHARE OF t`
	}
	authority, err := scanWorkOrderTokenAuthority(tx.QueryRow(ctx, query,
		store.AccountActive, binding.TokenID, binding.WorkspaceID, binding.WorkOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrWorkOrderTokenEnded
	}
	if err != nil {
		return translateBackendConflict(err)
	}
	return store.CheckWorkOrderTokenAuthority(authority, time.Now())
}

// RevokeWorkOrderToken implements store.WorkOrderTokenStore.
func (s *Store) RevokeWorkOrderToken(ctx context.Context, workOrderID, tokenID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeWorkOrderToken")
	workspaceID := workspace(ctx)
	if strings.TrimSpace(workspaceID) == "" {
		return store.ErrWorkspaceRequired
	}
	var found bool
	err := s.boundary.QueryRow(ctx, `WITH target AS (
			SELECT token_id FROM work_order_tokens WHERE workspace_id=$1 AND work_order_id=$2 AND token_id=$3
		), revoked AS (
			UPDATE work_order_tokens SET revoked_at=$4
			WHERE workspace_id=$1 AND work_order_id=$2 AND token_id=$3 AND revoked_at IS NULL
		)
		SELECT EXISTS (SELECT 1 FROM target)`, workspaceID, workOrderID, tokenID, time.Now().UTC()).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("work order token: %w", store.ErrNotFound)
	}
	return nil
}

// checkClaimWorkOrderTokenTx runs in the claim's transaction after the order
// row is locked. A claim that a token authenticates needs that token still
// unbound and usable, and the token row is locked until the claim commits.
func checkClaimWorkOrderTokenTx(ctx context.Context, tx pgx.Tx, workspaceID string, order core.WorkOrder, claim core.WorkOrderClaim) error {
	if claim.WorkOrderTokenID == "" {
		return nil
	}
	authority, err := scanWorkOrderTokenAuthority(tx.QueryRow(ctx, workOrderTokenAuthoritySelect+`WHERE t.workspace_id=$2 AND t.work_order_id=$3 AND t.token_id=$4 FOR UPDATE OF t`,
		store.AccountActive, workspaceID, order.ID, claim.WorkOrderTokenID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrWorkOrderTokenBindingLost
	}
	if err != nil {
		return err
	}
	// The clock is read after the row lock, so a token that expired while
	// the claim waited is refused.
	if authority.Token.AttemptID != "" || store.CheckWorkOrderTokenAuthority(authority, time.Now()) != nil {
		return store.ErrWorkOrderTokenBindingLost
	}
	return nil
}

// bindClaimWorkOrderTokensTx binds the claim's own token to the new attempt
// and revokes every other unbound token of the order, in the claim's
// transaction.
func bindClaimWorkOrderTokensTx(ctx context.Context, tx pgx.Tx, workspaceID string, order core.WorkOrder, claim core.WorkOrderClaim, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE work_order_tokens
		SET attempt_id=CASE WHEN token_id=$3 THEN $4 ELSE attempt_id END,
			revoked_at=CASE WHEN token_id=$3 THEN revoked_at ELSE $5 END
		WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id IS NULL AND revoked_at IS NULL`,
		workspaceID, order.ID, claim.WorkOrderTokenID, order.AttemptID, now); err != nil {
		return fmt.Errorf("bind work order tokens: %w", err)
	}
	return nil
}

// revokeIssuerWorkOrderTokensTx revokes every live token a person issued,
// in the account status transaction, so a reactivation restores none.
func revokeIssuerWorkOrderTokensTx(ctx context.Context, tx pgx.Tx, userID string, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE work_order_tokens SET revoked_at=$2 WHERE issuer_user_id=$1 AND revoked_at IS NULL`, userID, now); err != nil {
		return fmt.Errorf("revoke issuer work order tokens: %w", err)
	}
	return nil
}
