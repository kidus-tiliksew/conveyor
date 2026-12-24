package postgres

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.ReplyLinkStore = (*Store)(nil)

// lockReplyLinkCrateTx locks the crate row and returns its state. A crate
// that is missing or in another workspace is CrateNotFoundError. A
// reply-link writer locks the crate row first and then the reply-link row,
// and takes no task-operation, order, document, or environment lock
// (component-persistence; feature-production-feedback-people PE-2).
func lockReplyLinkCrateTx(ctx context.Context, tx pgx.Tx, workspaceID, crateID string) (store.CrateState, error) {
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM crates WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspaceID, crateID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &store.CrateNotFoundError{ID: crateID}
	}
	return store.CrateState(state), err
}

// CreateReplyLink implements store.ReplyLinkStore. The crate row lock
// serializes two creates, a revoke, and the close of the crate, and the
// partial unique index keeps one unrevoked link for a crate
// (component-reply-links invariant 2; req-production-feedback AC-9.1).
func (s *Store) CreateReplyLink(ctx context.Context, crateID string) (store.IssuedReplyLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateReplyLink")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.IssuedReplyLink{}, err
	}
	workspaceID := workspace(ctx)
	crateID = strings.TrimSpace(crateID)
	var issued store.IssuedReplyLink
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		state, err := lockReplyLinkCrateTx(ctx, tx, workspaceID, crateID)
		if err != nil {
			return err
		}
		if state != store.CrateOpen {
			return &store.CrateClosedError{ID: crateID}
		}
		minted, digest, err := store.MintReplyLink(crateID, actor.ID, time.Now())
		if err != nil {
			return err
		}
		if minted.Revoked, err = revokeReplyLinkTx(ctx, tx, q, workspaceID, crateID, actor, minted.CreatedAt, false); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO crate_reply_links (workspace_id, id, crate_id, digest, created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			workspaceID, minted.ID, crateID, digest, minted.CreatedBy, minted.CreatedAt); err != nil {
			return err
		}
		if err := insertReplyLinkEvent(ctx, q, workspaceID, actor, store.ReplyLinkCreatedEvent(minted.ReplyLink, minted.Revoked)); err != nil {
			return err
		}
		issued = minted
		return nil
	})
	if err != nil {
		return store.IssuedReplyLink{}, err
	}
	return issued, nil
}

// RevokeReplyLink implements store.ReplyLinkStore. A crate with no unrevoked
// link writes nothing (component-reply-links invariant 4).
func (s *Store) RevokeReplyLink(ctx context.Context, crateID string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeReplyLink")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return "", err
	}
	workspaceID := workspace(ctx)
	crateID = strings.TrimSpace(crateID)
	revoked := ""
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := lockReplyLinkCrateTx(ctx, tx, workspaceID, crateID); err != nil {
			return err
		}
		revoked, err = revokeReplyLinkTx(ctx, tx, q, workspaceID, crateID, actor, store.CrateTime(time.Now()), true)
		return err
	})
	if err != nil {
		return "", err
	}
	return revoked, nil
}

// revokeReplyLinkTx locks the crate's unrevoked link row, stamps it revoked
// by actor at at, and returns its ID, or "" when the crate has none. The
// caller already holds the crate row lock. With event set, it appends
// crate.reply_link_revoked: an explicit revoke and the close of a crate do,
// and a create names the revoked link in its own event
// (component-reply-links invariants 4 and 16).
func revokeReplyLinkTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, crateID string, actor store.Actor, at time.Time, event bool) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM crate_reply_links WHERE workspace_id=$1 AND crate_id=$2 AND revoked_at IS NULL FOR UPDATE`, workspaceID, crateID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE crate_reply_links SET revoked_by=$3, revoked_at=$4 WHERE workspace_id=$1 AND id=$2`, workspaceID, id, actor.ID, at); err != nil {
		return "", err
	}
	if event {
		if err := insertReplyLinkEvent(ctx, q, workspaceID, actor, store.ReplyLinkRevokedEvent(crateID, id, at)); err != nil {
			return "", err
		}
	}
	return id, nil
}

func insertReplyLinkEvent(ctx context.Context, q *db.Queries, workspaceID string, actor store.Actor, event core.Event) error {
	_, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
		WorkspaceID: workspaceID, Kind: event.Kind, ActorID: actor.ID, ActorRole: string(actor.Role),
		PayloadJson: event.Payload, At: timestamp(event.At),
	})
	return err
}

// ActiveReplyLink implements store.ReplyLinkStore in one statement that
// reads the crate and its unrevoked link.
func (s *Store) ActiveReplyLink(ctx context.Context, crateID string) (*store.ReplyLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ActiveReplyLink")
	workspaceID := workspace(ctx)
	crateID = strings.TrimSpace(crateID)
	var linkID, createdBy pgtype.Text
	var createdAt pgtype.Timestamptz
	err := s.boundary.QueryRow(ctx, `SELECT l.id, l.created_by, l.created_at FROM crates c
LEFT JOIN crate_reply_links l ON l.workspace_id=c.workspace_id AND l.crate_id=c.id AND l.revoked_at IS NULL
WHERE c.workspace_id=$1 AND c.id=$2`, workspaceID, crateID).Scan(&linkID, &createdBy, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &store.CrateNotFoundError{ID: crateID}
	}
	if err != nil {
		return nil, err
	}
	if !linkID.Valid {
		return nil, nil
	}
	return &store.ReplyLink{ID: linkID.String, CrateID: crateID, CreatedBy: createdBy.String, CreatedAt: createdAt.Time.UTC()}, nil
}

// ReplyLinkByDigest implements store.ReplyLinkStore. The unique digest index
// finds the row, and the stored digest is compared again in constant time
// (component-reply-links invariant 3). A link of an archived workspace reads
// as an unknown one.
func (s *Store) ReplyLinkByDigest(ctx context.Context, digest []byte) (store.ReplyLinkRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReplyLinkByDigest")
	if len(digest) != store.ReplyLinkDigestSize {
		return store.ReplyLinkRecord{}, store.ErrNotFound
	}
	var record store.ReplyLinkRecord
	var revokedBy pgtype.Text
	var createdAt time.Time
	var revokedAt pgtype.Timestamptz
	err := s.boundary.QueryRow(ctx, `SELECT l.workspace_id, l.id, l.crate_id, l.digest, l.created_by, l.created_at, l.revoked_by, l.revoked_at
FROM crate_reply_links l JOIN workspaces w ON w.id=l.workspace_id AND NOT w.archived WHERE l.digest=$1`, digest).
		Scan(&record.Workspace, &record.ID, &record.CrateID, &record.Digest, &record.CreatedBy, &createdAt, &revokedBy, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ReplyLinkRecord{}, store.ErrNotFound
	}
	if err != nil {
		return store.ReplyLinkRecord{}, err
	}
	if subtle.ConstantTimeCompare(record.Digest, digest) != 1 {
		return store.ReplyLinkRecord{}, store.ErrNotFound
	}
	record.CreatedAt = createdAt.UTC()
	record.RevokedBy = revokedBy.String
	if revokedAt.Valid {
		at := revokedAt.Time.UTC()
		record.RevokedAt = &at
	}
	return record, nil
}
