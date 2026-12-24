package singlestore

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.ReplyLinkStore = (*Store)(nil)

// replyLinkClaimKey names the per-crate reply-link claim. Its holder names
// the reply-link row that the last write under the claim changed and the
// revision that write stamped on it, as "<link id>:<revision>". A commit that
// spans partitions can release a lock row before the rows it wrote are
// visible, so the next writer waits until the named row shows that revision
// before it decides which link to revoke (component-persistence invariant 8).
// A create names the new row, which shares a partition with the row it
// revoked. A revoke and the close of a crate name the row they stamped
// revoked.
func replyLinkClaimKey(workspaceID, crateID string) string {
	return "crate-reply-link:" + workspaceID + ":" + crateID
}

func replyLinkHolder(linkID string, revision int64) string {
	return linkID + ":" + strconv.FormatInt(revision, 10)
}

func parseReplyLinkHolder(holder string) (string, int64, error) {
	cut := strings.LastIndexByte(holder, ':')
	if cut <= 0 {
		return "", 0, fmt.Errorf("reply link claim holder %q names no record", holder)
	}
	revision, err := strconv.ParseInt(holder[cut+1:], 10, 64)
	if err != nil || revision <= 0 {
		return "", 0, fmt.Errorf("reply link claim holder %q names no record", holder)
	}
	return holder[:cut], revision, nil
}

// errNoReplyLink rolls back a revoke that found no unrevoked link, so the
// lock rows it upserted are not written either (component-reply-links
// invariant 4).
var errNoReplyLink = errors.New("the crate has no unrevoked reply link")

// lockReplyLinkCrateTx takes the crate-state claim and then the crate row
// lock, in the order every crate write takes them, and returns the crate's
// state as the claim holder records it. A crate that is missing or in
// another workspace is CrateNotFoundError.
func lockReplyLinkCrateTx(ctx context.Context, tx *sql.Tx, ws, crateID string) (store.CrateState, error) {
	holder, err := claimKey(ctx, tx, crateStateKey(ws, crateID))
	if err != nil {
		return "", err
	}
	var state string
	err = tx.QueryRowContext(ctx, `SELECT state FROM crates WHERE workspace_id=? AND id=? FOR UPDATE`, ws, crateID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &store.CrateNotFoundError{ID: crateID}
	}
	if err != nil {
		return "", err
	}
	if holder == string(store.CrateOpen) || holder == string(store.CrateClosed) {
		state = holder
	}
	return store.CrateState(state), nil
}

// awaitReplyLinkClaimTx takes the crate's reply-link claim after the crate
// row lock and waits until the row its holder names shows the named
// revision. A wait that runs out returns store.ErrRetryable, and the caller's
// transaction rolls back with nothing written.
func awaitReplyLinkClaimTx(ctx context.Context, tx *sql.Tx, ws, crateID string) (string, error) {
	key := replyLinkClaimKey(ws, crateID)
	holder, err := claimKey(ctx, tx, key)
	if err != nil || holder == "" {
		return key, err
	}
	linkID, revision, err := parseReplyLinkHolder(holder)
	if err != nil {
		return "", err
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM crate_reply_links WHERE workspace_id=? AND id=? AND revision>=?`, ws, linkID, revision).Scan(&count); err != nil {
			return false, err
		}
		return count > 0, nil
	})
	if err != nil {
		return "", err
	}
	if !visible {
		return "", fmt.Errorf("%w: claimed reply link %s revision %d is not visible", store.ErrRetryable, linkID, revision)
	}
	return key, nil
}

// revokeReplyLinkTx takes the reply-link claim, locks the crate's unrevoked
// link row, stamps it revoked by actorID at at with the next revision, names
// it on the claim, and returns its ID, or "" when the crate has none. The
// caller already holds the crate row lock. With event set, it appends
// crate.reply_link_revoked. A create names the revoked link in its own event
// (component-reply-links invariants 4 and 16).
func revokeReplyLinkTx(ctx context.Context, tx *sql.Tx, ws, crateID, actorID string, at time.Time, event bool) (string, error) {
	key, err := awaitReplyLinkClaimTx(ctx, tx, ws, crateID)
	if err != nil {
		return "", err
	}
	var id string
	var revision int64
	err = tx.QueryRowContext(ctx, `SELECT id, revision FROM crate_reply_links WHERE workspace_id=? AND crate_id=? AND revoked_at IS NULL ORDER BY created_at DESC, id DESC LIMIT 1 FOR UPDATE`, ws, crateID).Scan(&id, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	revision++
	if _, err := tx.ExecContext(ctx, `UPDATE crate_reply_links SET revoked_by=?, revoked_at=?, revision=? WHERE workspace_id=? AND id=?`, actorID, at, revision, ws, id); err != nil {
		return "", err
	}
	if event {
		if err := insertWorkspaceEvent(ctx, tx, store.ReplyLinkRevokedEvent(crateID, id, at)); err != nil {
			return "", err
		}
	}
	if err := setClaim(ctx, tx, key, replyLinkHolder(id, revision)); err != nil {
		return "", err
	}
	return id, nil
}

// CreateReplyLink implements store.ReplyLinkStore. The crate row lock
// serializes two creates, a revoke, and the close of the crate, and the
// reply-link claim makes the earlier link visible before it is revoked, so a
// crate holds at most one unrevoked link (component-reply-links invariant 2;
// req-production-feedback AC-9.1).
func (s *Store) CreateReplyLink(ctx context.Context, crateID string) (store.IssuedReplyLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateReplyLink")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return store.IssuedReplyLink{}, err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.IssuedReplyLink{}, err
	}
	crateID = strings.TrimSpace(crateID)
	var issued store.IssuedReplyLink
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		state, err := lockReplyLinkCrateTx(ctx, tx, ws, crateID)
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
		if minted.Revoked, err = revokeReplyLinkTx(ctx, tx, ws, crateID, actor.ID, minted.CreatedAt, false); err != nil {
			return err
		}
		const revision = 1
		if _, err := tx.ExecContext(ctx, `INSERT INTO crate_reply_links (workspace_id, id, crate_id, digest, created_by, created_at, revision) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			ws, minted.ID, crateID, digest, minted.CreatedBy, minted.CreatedAt, revision); err != nil {
			return err
		}
		if err := insertWorkspaceEvent(ctx, tx, store.ReplyLinkCreatedEvent(minted.ReplyLink, minted.Revoked)); err != nil {
			return err
		}
		if err := setClaim(ctx, tx, replyLinkClaimKey(ws, crateID), replyLinkHolder(minted.ID, revision)); err != nil {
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
// link rolls the transaction back, so it writes nothing, not even a lock row
// (component-reply-links invariant 4).
func (s *Store) RevokeReplyLink(ctx context.Context, crateID string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RevokeReplyLink")
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return "", err
	}
	ws, err := workspace(ctx)
	if err != nil {
		return "", err
	}
	crateID = strings.TrimSpace(crateID)
	revoked := ""
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := lockReplyLinkCrateTx(ctx, tx, ws, crateID); err != nil {
			return err
		}
		id, err := revokeReplyLinkTx(ctx, tx, ws, crateID, actor.ID, store.CrateTime(time.Now()), true)
		if err != nil {
			return err
		}
		if id == "" {
			return errNoReplyLink
		}
		revoked = id
		return nil
	})
	if errors.Is(err, errNoReplyLink) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return revoked, nil
}

// ActiveReplyLink implements store.ReplyLinkStore in one statement that
// reads the crate and its unrevoked link.
func (s *Store) ActiveReplyLink(ctx context.Context, crateID string) (*store.ReplyLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ActiveReplyLink")
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	crateID = strings.TrimSpace(crateID)
	var linkID, createdBy sql.NullString
	var createdAt sql.NullTime
	err = documentRow(ctx, s.db, `SELECT l.id, l.created_by, l.created_at FROM crates c
LEFT JOIN crate_reply_links l ON l.workspace_id=c.workspace_id AND l.crate_id=c.id AND l.revoked_at IS NULL
WHERE c.workspace_id=? AND c.id=? ORDER BY l.created_at DESC, l.id DESC LIMIT 1`, ws, crateID).Scan(&linkID, &createdBy, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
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

// ReplyLinkByDigest implements store.ReplyLinkStore. The digest key finds the
// row in any workspace, and the stored digest is compared again in constant
// time (component-reply-links invariant 3). A link of an archived workspace
// reads as an unknown one.
func (s *Store) ReplyLinkByDigest(ctx context.Context, digest []byte) (store.ReplyLinkRecord, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReplyLinkByDigest")
	if len(digest) != store.ReplyLinkDigestSize {
		return store.ReplyLinkRecord{}, store.ErrNotFound
	}
	var record store.ReplyLinkRecord
	var revokedBy sql.NullString
	var createdAt time.Time
	var revokedAt sql.NullTime
	err := backendRow(ctx, s.db, `SELECT l.workspace_id, l.id, l.crate_id, l.digest, l.created_by, l.created_at, l.revoked_by, l.revoked_at
FROM crate_reply_links l JOIN workspaces w ON w.id=l.workspace_id WHERE l.digest=? AND w.archived=FALSE LIMIT 1`, digest).
		Scan(&record.Workspace, &record.ID, &record.CrateID, &record.Digest, &record.CreatedBy, &createdAt, &revokedBy, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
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
