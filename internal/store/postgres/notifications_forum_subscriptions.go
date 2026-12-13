package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Forum thread subscriptions (migration 195; component-operator-notifications
// v5, Public surfaces and invariant 18; req-operator-notifications AC-6.1).
// The statements are direct pgx through the store's error-translating
// boundary, with no generated binding.
const (
	forumSubscriptionColumns = `workspace_id, thread_id, user_id, state, updated_at`
	forumSubscriptionGet     = `SELECT ` + forumSubscriptionColumns + ` FROM forum_thread_subscriptions WHERE workspace_id = $1 AND thread_id = $2 AND user_id = $3`
	forumSubscriptionList    = `SELECT ` + forumSubscriptionColumns + ` FROM forum_thread_subscriptions WHERE workspace_id = $1 AND thread_id = $2 ORDER BY user_id COLLATE "C"`
	// forumSubscriptionSet records the explicit state in one upsert and
	// returns the row it wrote.
	forumSubscriptionSet = `INSERT INTO forum_thread_subscriptions (` + forumSubscriptionColumns + `) VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (workspace_id, thread_id, user_id) DO UPDATE SET state = EXCLUDED.state, updated_at = EXCLUDED.updated_at
RETURNING ` + forumSubscriptionColumns
	// forumSubscriptionEnsure inserts subscribed only when no row exists.
	// A conflict on the key changes nothing; every other failure, such as a
	// missing thread or person, is an error.
	forumSubscriptionEnsure = `INSERT INTO forum_thread_subscriptions (` + forumSubscriptionColumns + `) VALUES ($1, $2, $3, 'subscribed', $4)
ON CONFLICT (workspace_id, thread_id, user_id) DO NOTHING`
)

// GetForumThreadSubscription implements store.ForumSubscriptionStore. A
// person with no row reads false and nothing is written.
func (s *Store) GetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string) (store.ForumThreadSubscription, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumThreadSubscription")
	if err := store.RequireForumThreadSubscriptionKey(workspaceID, threadID, userID); err != nil {
		return store.ForumThreadSubscription{}, false, err
	}
	subscription, err := scanForumThreadSubscription(s.boundary.QueryRow(ctx, forumSubscriptionGet, workspaceID, threadID, userID))
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrNotFound) {
		return store.ForumThreadSubscription{}, false, nil
	}
	if err != nil {
		return store.ForumThreadSubscription{}, false, translateBackendConflict(err)
	}
	return subscription, true, nil
}

// ListForumThreadSubscriptions implements store.ForumSubscriptionStore:
// every explicit row of one thread, both states, ordered by user ID. A scan
// or iteration error fails the whole read, so no partial list is returned.
func (s *Store) ListForumThreadSubscriptions(ctx context.Context, workspaceID, threadID string) ([]store.ForumThreadSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumThreadSubscriptions")
	if err := store.RequireForumThreadSubscriptionThreadKey(workspaceID, threadID); err != nil {
		return nil, err
	}
	rows, err := s.boundary.Query(ctx, forumSubscriptionList, workspaceID, threadID)
	if err != nil {
		return nil, translateBackendConflict(err)
	}
	defer rows.Close()
	var subscriptions []store.ForumThreadSubscription
	for rows.Next() {
		subscription, err := scanForumThreadSubscription(rows)
		if err != nil {
			return nil, translateBackendConflict(err)
		}
		subscriptions = append(subscriptions, subscription)
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return subscriptions, nil
}

// SetForumThreadSubscription implements store.ForumSubscriptionStore with
// one upsert.
func (s *Store) SetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID, state string, at time.Time) (store.ForumThreadSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetForumThreadSubscription")
	prepared, err := store.PrepareForumThreadSubscription(workspaceID, threadID, userID, state, at)
	if err != nil {
		return store.ForumThreadSubscription{}, err
	}
	written, err := scanForumThreadSubscription(s.boundary.QueryRow(ctx, forumSubscriptionSet,
		prepared.WorkspaceID, prepared.ThreadID, prepared.UserID, prepared.State, timestamp(prepared.UpdatedAt)))
	if err != nil {
		return store.ForumThreadSubscription{}, translateBackendConflict(err)
	}
	return written, nil
}

// EnsureForumThreadSubscription implements store.ForumSubscriptionStore with
// one insert that does nothing on a key conflict, so the check of an
// existing row and the write are one atomic statement.
func (s *Store) EnsureForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureForumThreadSubscription")
	prepared, err := store.PrepareForumThreadSubscription(workspaceID, threadID, userID, store.ForumSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	if _, err := s.boundary.Exec(ctx, forumSubscriptionEnsure, prepared.WorkspaceID, prepared.ThreadID, prepared.UserID, timestamp(prepared.UpdatedAt)); err != nil {
		return translateBackendConflict(err)
	}
	return nil
}

func scanForumThreadSubscription(row pgx.Row) (store.ForumThreadSubscription, error) {
	var subscription store.ForumThreadSubscription
	var updatedAt pgtype.Timestamptz
	if err := row.Scan(&subscription.WorkspaceID, &subscription.ThreadID, &subscription.UserID, &subscription.State, &updatedAt); err != nil {
		return store.ForumThreadSubscription{}, err
	}
	subscription.UpdatedAt = store.NotificationTime(updatedAt.Time)
	return subscription, nil
}
