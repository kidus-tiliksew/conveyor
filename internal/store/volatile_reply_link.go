package store

import (
	"context"
	"crypto/subtle"
	"strings"
	"time"
)

var _ ReplyLinkStore = (*memory)(nil)

// The volatile reply-link state mirrors crate_reply_links. Every write runs
// under the memory write mutex, which also holds crate edits, so a create, a
// revoke, and the close of a crate are serialized as the crate row lock
// serializes them on the durable backends (component-reply-links invariants
// 2 and 4).

// CreateReplyLink implements ReplyLinkStore.
func (m *memory) CreateReplyLink(ctx context.Context, crateID string) (IssuedReplyLink, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return IssuedReplyLink{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	crateID = strings.TrimSpace(crateID)
	m.mu.Lock()
	defer m.mu.Unlock()
	crate, ok := m.crates[memoryScopedKey{workspace: workspace, id: crateID}]
	if !ok {
		return IssuedReplyLink{}, &CrateNotFoundError{ID: crateID}
	}
	if crate.State != CrateOpen {
		return IssuedReplyLink{}, &CrateClosedError{ID: crateID}
	}
	issued, digest, err := MintReplyLink(crateID, actor.ID, time.Now())
	if err != nil {
		return IssuedReplyLink{}, err
	}
	issued.Revoked = m.revokeReplyLinkLocked(ctx, workspace, crateID, actor.ID, issued.CreatedAt, false)
	if m.replyLinks == nil {
		m.replyLinks = map[memoryScopedKey]ReplyLinkRecord{}
	}
	m.replyLinks[memoryScopedKey{workspace: workspace, id: issued.ID}] = ReplyLinkRecord{ReplyLink: issued.ReplyLink, Workspace: workspace, Digest: digest}
	m.appendEventLocked(ctx, ReplyLinkCreatedEvent(issued.ReplyLink, issued.Revoked))
	return issued, nil
}

// RevokeReplyLink implements ReplyLinkStore.
func (m *memory) RevokeReplyLink(ctx context.Context, crateID string) (string, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	workspace := workspaceOrDefault(ctx, "")
	crateID = strings.TrimSpace(crateID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.crates[memoryScopedKey{workspace: workspace, id: crateID}]; !ok {
		return "", &CrateNotFoundError{ID: crateID}
	}
	return m.revokeReplyLinkLocked(ctx, workspace, crateID, actor.ID, CrateTime(time.Now()), true), nil
}

// revokeReplyLinkLocked stamps the crate's unrevoked link revoked by actor at
// at and returns its ID, or "" when the crate has none. With event set, it
// appends crate.reply_link_revoked. A create names the revoked link in its
// own event instead.
func (m *memory) revokeReplyLinkLocked(ctx context.Context, workspace, crateID, actor string, at time.Time, event bool) string {
	for key, record := range m.replyLinks {
		if key.workspace != workspace || record.CrateID != crateID || record.RevokedAt != nil {
			continue
		}
		revokedAt := at
		record.RevokedBy, record.RevokedAt = actor, &revokedAt
		m.replyLinks[key] = record
		if event {
			m.appendEventLocked(ctx, ReplyLinkRevokedEvent(crateID, record.ID, at))
		}
		return record.ID
	}
	return ""
}

// ActiveReplyLink implements ReplyLinkStore.
func (m *memory) ActiveReplyLink(ctx context.Context, crateID string) (*ReplyLink, error) {
	workspace := workspaceOrDefault(ctx, "")
	crateID = strings.TrimSpace(crateID)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.crates[memoryScopedKey{workspace: workspace, id: crateID}]; !ok {
		return nil, &CrateNotFoundError{ID: crateID}
	}
	for key, record := range m.replyLinks {
		if key.workspace == workspace && record.CrateID == crateID && record.RevokedAt == nil {
			link := record.ReplyLink
			return &link, nil
		}
	}
	return nil, nil
}

// ReplyLinkByDigest implements ReplyLinkStore. Each stored digest is
// compared in constant time (component-reply-links invariant 3).
func (m *memory) ReplyLinkByDigest(_ context.Context, digest []byte) (ReplyLinkRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.replyLinkByDigestLocked(digest)
}

// ReplyLinkByDigest implements ReplyLinkStore over the workspaces of the full
// test backend: a link of an archived workspace reads as an unknown one.
func (m *volatileMemory) ReplyLinkByDigest(_ context.Context, digest []byte) (ReplyLinkRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, err := m.replyLinkByDigestLocked(digest)
	if err != nil {
		return ReplyLinkRecord{}, err
	}
	if m.archivedLocked(record.Workspace) {
		return ReplyLinkRecord{}, ErrNotFound
	}
	return record, nil
}

func (m *memory) replyLinkByDigestLocked(digest []byte) (ReplyLinkRecord, error) {
	if len(digest) != ReplyLinkDigestSize {
		return ReplyLinkRecord{}, ErrNotFound
	}
	for _, record := range m.replyLinks {
		if subtle.ConstantTimeCompare(record.Digest, digest) == 1 {
			return cloneReplyLinkRecord(record), nil
		}
	}
	return ReplyLinkRecord{}, ErrNotFound
}

func cloneReplyLinkRecord(record ReplyLinkRecord) ReplyLinkRecord {
	record.Digest = append([]byte(nil), record.Digest...)
	if record.RevokedAt != nil {
		at := *record.RevokedAt
		record.RevokedAt = &at
	}
	return record
}
