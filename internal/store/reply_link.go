package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Reply link events (component-reply-links v1 invariant 16). Both are
// task-less workspace events that raise one `workspace` notice.
const (
	CrateReplyLinkCreatedEvent = "crate.reply_link_created"
	CrateReplyLinkRevokedEvent = "crate.reply_link_revoked"
)

// ReplyLinkPrefix opens every reply link value:
// cv_reply_<link id>_<secret>. The value belongs to no person and carries no
// authority (component-reply-links invariant 1; DEC-148).
const ReplyLinkPrefix = "cv_reply_"

const (
	replyLinkIDPrefix   = "reply_"
	replyLinkIDBytes    = 12
	replyLinkSecretSize = 32
	// ReplyLinkDigestSize is the size of the stored SHA-256 digest.
	ReplyLinkDigestSize = sha256.Size
)

// ReplyLink is the metadata of a crate's reply link that a read serves: the
// link's ID, who created it, and when. It holds no value and no digest
// (component-reply-links invariant 3, Public surfaces).
type ReplyLink struct {
	ID        string    `json:"id"`
	CrateID   string    `json:"-"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// IssuedReplyLink is a link that a create just stored, with its value. Only
// the answer of the create route carries the value, once
// (component-reply-links invariant 3).
type IssuedReplyLink struct {
	ReplyLink
	Value string `json:"value"`
	// Revoked is the ID of the link the create revoked, or "".
	Revoked string `json:"-"`
}

// ReplyLinkRecord is a stored link as the store keeps it: its workspace,
// crate, digest, and revocation. No route serves it. ReplyLinkByDigest
// returns it, so the public routes can tell an active link from a revoked one
// without saying which (component-reply-links invariants 5 and 10).
type ReplyLinkRecord struct {
	ReplyLink
	Workspace string
	Digest    []byte
	RevokedBy string
	RevokedAt *time.Time
}

// Active reports whether the link is not revoked (component-reply-links
// invariant 5).
func (r ReplyLinkRecord) Active() bool { return r.RevokedAt == nil }

// ReplyLinkStore keeps the reply links of crates (component-reply-links v1
// invariants 2 to 4 and 16; req-production-feedback AC-9.1, AC-9.6). Every
// write runs in one transaction with its event. A writer locks the crate row
// when it reads the crate and then the reply-link row, and takes no
// task-operation, order, document, or environment lock
// (component-persistence; feature-production-feedback-people PE-2). A crate
// that is missing or in another workspace is CrateNotFoundError.
type ReplyLinkStore interface {
	// CreateReplyLink stores a new link for the open crate, with the actor
	// as its creator, and revokes the crate's unrevoked link in the same
	// transaction, so a crate holds at most one unrevoked link. It appends
	// crate.reply_link_created. A closed crate is CrateClosedError and
	// records nothing. The value is returned only after the commit.
	CreateReplyLink(ctx context.Context, crateID string) (IssuedReplyLink, error)
	// RevokeReplyLink revokes the crate's unrevoked link with the actor and
	// the time, appends crate.reply_link_revoked, and returns the link's ID.
	// It returns "", and writes nothing, when the crate has no unrevoked
	// link.
	RevokeReplyLink(ctx context.Context, crateID string) (revokedID string, err error)
	// ActiveReplyLink returns the crate's unrevoked link, or nil when it has
	// none.
	ActiveReplyLink(ctx context.Context, crateID string) (*ReplyLink, error)
	// ReplyLinkByDigest returns the stored link whose digest equals digest,
	// in any workspace and in either state. An unknown digest is
	// ErrNotFound. The caller reads the workspace and crate from the record.
	ReplyLinkByDigest(ctx context.Context, digest []byte) (ReplyLinkRecord, error)
}

// MintReplyLink mints a link as MintEnvironmentKey mints a key: the ID
// reply_<16 characters> from 12 random bytes, the value
// cv_reply_<link id>_<secret> with a secret of 32 random bytes from the
// system's secure source, and the SHA-256 of the whole value. A backend
// stores the digest and never the value (component-reply-links invariant 3;
// req-security-boundaries AC-2.8).
func MintReplyLink(crateID, createdBy string, now time.Time) (IssuedReplyLink, []byte, error) {
	random := make([]byte, replyLinkIDBytes+replyLinkSecretSize)
	if _, err := rand.Read(random); err != nil {
		return IssuedReplyLink{}, nil, fmt.Errorf("generate reply link: %w", err)
	}
	id := replyLinkIDPrefix + base64.RawURLEncoding.EncodeToString(random[:replyLinkIDBytes])
	value := ReplyLinkPrefix + id + "_" + base64.RawURLEncoding.EncodeToString(random[replyLinkIDBytes:])
	return IssuedReplyLink{
		ReplyLink: ReplyLink{ID: id, CrateID: crateID, CreatedBy: createdBy, CreatedAt: CrateTime(now)},
		Value:     value,
	}, ReplyLinkDigest(value), nil
}

// ReplyLinkDigest is the SHA-256 of a presented link value.
func ReplyLinkDigest(value string) []byte {
	sum := sha256.Sum256([]byte(value))
	return sum[:]
}

// ReplyLinkCreatedPayload is the payload of crate.reply_link_created: the
// crate, the new link, and the link it revoked when there was one. It holds
// no value and no digest (component-reply-links invariants 3 and 16).
type ReplyLinkCreatedPayload struct {
	CrateID     string `json:"crate_id"`
	LinkID      string `json:"link_id"`
	RevokedLink string `json:"revoked_link_id,omitempty"`
}

// ReplyLinkRevokedPayload is the payload of crate.reply_link_revoked.
type ReplyLinkRevokedPayload struct {
	CrateID string `json:"crate_id"`
	LinkID  string `json:"link_id"`
}

// ReplyLinkCreatedEvent returns the create event of link, which revoked
// revokedID ("" for none).
func ReplyLinkCreatedEvent(link ReplyLink, revokedID string) core.Event {
	return core.Event{Kind: CrateReplyLinkCreatedEvent, At: link.CreatedAt, Payload: replyLinkPayload(ReplyLinkCreatedPayload{CrateID: link.CrateID, LinkID: link.ID, RevokedLink: revokedID})}
}

// ReplyLinkRevokedEvent returns the revoke event of the crate's link.
func ReplyLinkRevokedEvent(crateID, linkID string, at time.Time) core.Event {
	return core.Event{Kind: CrateReplyLinkRevokedEvent, At: at, Payload: replyLinkPayload(ReplyLinkRevokedPayload{CrateID: crateID, LinkID: linkID})}
}

func replyLinkPayload(payload any) json.RawMessage { return core.JSONPayload(payload) }
