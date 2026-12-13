package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Forum thread subscriptions (migration 0065; component-operator-
// notifications v5, Public surfaces and invariant 18;
// req-operator-notifications AC-6.1). Every statement names the whole shard
// key, (workspace_id, thread_id), so it runs on one partition.
const (
	forumSubscriptionColumns = `workspace_id, thread_id, user_id, state, updated_at`
	forumSubscriptionGet     = `SELECT ` + forumSubscriptionColumns + ` FROM forum_thread_subscriptions WHERE workspace_id=? AND thread_id=? AND user_id=?`
	forumSubscriptionList    = `SELECT ` + forumSubscriptionColumns + ` FROM forum_thread_subscriptions WHERE workspace_id=? AND thread_id=? ORDER BY user_id`
	// forumSubscriptionSet records the explicit state in one upsert.
	forumSubscriptionSet = `INSERT INTO forum_thread_subscriptions (` + forumSubscriptionColumns + `) VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE state=VALUES(state), updated_at=VALUES(updated_at)`
	// forumSubscriptionEnsure inserts subscribed when no row exists. A
	// duplicate key assigns a column to itself, so a stored row of either
	// state keeps its state and update time. Any other failure is an error.
	forumSubscriptionEnsure = `INSERT INTO forum_thread_subscriptions (` + forumSubscriptionColumns + `) VALUES (?, ?, ?, 'subscribed', ?) ON DUPLICATE KEY UPDATE user_id=user_id`
)

// GetForumThreadSubscription implements store.ForumSubscriptionStore. A
// person with no row reads false and nothing is written.
func (s *Store) GetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string) (store.ForumThreadSubscription, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumThreadSubscription")
	if err := store.RequireForumThreadSubscriptionKey(workspaceID, threadID, userID); err != nil {
		return store.ForumThreadSubscription{}, false, err
	}
	subscription, err := scanForumThreadSubscription(backendRow(ctx, s.db, forumSubscriptionGet, workspaceID, threadID, userID))
	if errors.Is(err, sql.ErrNoRows) {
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
	rows, err := backendRows(ctx, s.db, forumSubscriptionList, workspaceID, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subscriptions []store.ForumThreadSubscription
	for rows.Next() {
		subscription, err := scanForumThreadSubscription(rows)
		if err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, subscription)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(subscriptions, func(a, b store.ForumThreadSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return subscriptions, nil
}

// SetForumThreadSubscription implements store.ForumSubscriptionStore with
// one upsert on the thread's partition.
func (s *Store) SetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID, state string, at time.Time) (store.ForumThreadSubscription, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetForumThreadSubscription")
	prepared, err := store.PrepareForumThreadSubscription(workspaceID, threadID, userID, state, at)
	if err != nil {
		return store.ForumThreadSubscription{}, err
	}
	if _, err := backendExec(ctx, s.db, forumSubscriptionSet, prepared.WorkspaceID, prepared.ThreadID, prepared.UserID, prepared.State, prepared.UpdatedAt); err != nil {
		return store.ForumThreadSubscription{}, err
	}
	return prepared, nil
}

// EnsureForumThreadSubscription implements store.ForumSubscriptionStore
// with one insert on the thread's partition that changes nothing on a
// duplicate key, so the check of an existing row and the write are one
// atomic statement.
func (s *Store) EnsureForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string, at time.Time) error {
	ctx = dbmetrics.WithReadLabel(ctx, "EnsureForumThreadSubscription")
	prepared, err := store.PrepareForumThreadSubscription(workspaceID, threadID, userID, store.ForumSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	if _, err := backendExec(ctx, s.db, forumSubscriptionEnsure, prepared.WorkspaceID, prepared.ThreadID, prepared.UserID, prepared.UpdatedAt); err != nil {
		return err
	}
	return nil
}

func scanForumThreadSubscription(row interface{ Scan(...any) error }) (store.ForumThreadSubscription, error) {
	var subscription store.ForumThreadSubscription
	if err := row.Scan(&subscription.WorkspaceID, &subscription.ThreadID, &subscription.UserID, &subscription.State, &subscription.UpdatedAt); err != nil {
		return store.ForumThreadSubscription{}, err
	}
	subscription.UpdatedAt = store.NotificationTime(subscription.UpdatedAt)
	return subscription, nil
}
