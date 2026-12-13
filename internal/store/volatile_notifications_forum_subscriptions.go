package store

import (
	"context"
	"slices"
	"strings"
	"time"
)

// forumSubscriptionKey is the exact (workspace_id, thread_id, user_id) key
// of one Forum thread subscription (component-operator-notifications v5,
// Public surfaces).
type forumSubscriptionKey struct{ workspaceID, threadID, userID string }

// GetForumThreadSubscription implements ForumSubscriptionStore. A person
// with no row reads false and nothing is written.
func (m *volatileMemory) GetForumThreadSubscription(_ context.Context, workspaceID, threadID, userID string) (ForumThreadSubscription, bool, error) {
	if err := RequireForumThreadSubscriptionKey(workspaceID, threadID, userID); err != nil {
		return ForumThreadSubscription{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	subscription, ok := m.notificationState.forumSubscriptions[forumSubscriptionKey{workspaceID, threadID, userID}]
	return subscription, ok, nil
}

// ListForumThreadSubscriptions implements ForumSubscriptionStore: every
// explicit row of one thread, both states, ordered by user ID.
func (m *volatileMemory) ListForumThreadSubscriptions(_ context.Context, workspaceID, threadID string) ([]ForumThreadSubscription, error) {
	if err := RequireForumThreadSubscriptionThreadKey(workspaceID, threadID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var subscriptions []ForumThreadSubscription
	for key, subscription := range m.notificationState.forumSubscriptions {
		if key.workspaceID == workspaceID && key.threadID == threadID {
			subscriptions = append(subscriptions, subscription)
		}
	}
	slices.SortFunc(subscriptions, func(a, b ForumThreadSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return subscriptions, nil
}

// SetForumThreadSubscription implements ForumSubscriptionStore. One mutex
// hold replaces the row, so concurrent callers leave one row for the key.
func (m *volatileMemory) SetForumThreadSubscription(_ context.Context, workspaceID, threadID, userID, state string, at time.Time) (ForumThreadSubscription, error) {
	subscription, err := PrepareForumThreadSubscription(workspaceID, threadID, userID, state, at)
	if err != nil {
		return ForumThreadSubscription{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notificationState.forumSubscriptions[forumSubscriptionKey{workspaceID, threadID, userID}] = subscription
	return subscription, nil
}

// EnsureForumThreadSubscription implements ForumSubscriptionStore. One
// mutex hold checks and inserts, so the check and the write are one atomic
// step and a stored row of either state is never changed.
func (m *volatileMemory) EnsureForumThreadSubscription(_ context.Context, workspaceID, threadID, userID string, at time.Time) error {
	subscription, err := PrepareForumThreadSubscription(workspaceID, threadID, userID, ForumSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	key := forumSubscriptionKey{workspaceID, threadID, userID}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.notificationState.forumSubscriptions[key]; !exists {
		m.notificationState.forumSubscriptions[key] = subscription
	}
	return nil
}
