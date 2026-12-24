package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// notificationDigestSourceKey is the exact (user_id, source_event_key) pair
// that identifies one digest entry (component-operator-notifications
// invariant 8).
type notificationDigestSourceKey struct{ userID, sourceEventKey string }

// notificationState holds the notification tables of the volatile backend.
// Every read and write holds the memory mutex.
type notificationState struct {
	preferences   map[string]NotificationPreferences
	entries       map[string]NotificationDigestEntry
	sources       map[notificationDigestSourceKey]string
	subscriptions map[taskSubscriptionKey]TaskSubscription
	// forumSubscriptions holds the Forum thread subscription rows
	// (volatile_notifications_forum_subscriptions.go).
	forumSubscriptions map[forumSubscriptionKey]ForumThreadSubscription
}

// taskSubscriptionKey is the exact (workspace_id, task_id, user_id) key of
// one task subscription (component-operator-notifications, Public surfaces).
type taskSubscriptionKey struct{ workspaceID, taskID, userID string }

func newNotificationState() notificationState {
	return notificationState{
		preferences:   map[string]NotificationPreferences{},
		entries:       map[string]NotificationDigestEntry{},
		sources:       map[notificationDigestSourceKey]string{},
		subscriptions: map[taskSubscriptionKey]TaskSubscription{},

		forumSubscriptions: map[forumSubscriptionKey]ForumThreadSubscription{},
	}
}

// GetNotificationPreferences implements NotificationStore. A person with no
// saved set reads the zero-value set and nothing is written.
func (m *volatileMemory) GetNotificationPreferences(_ context.Context, userID string) (NotificationPreferences, error) {
	if err := RequireNotificationUser(userID); err != nil {
		return NotificationPreferences{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return CloneNotificationPreferences(m.notificationState.preferences[userID]), nil
}

// PutNotificationPreferences implements NotificationStore. The memory mutex
// covers the version check and the replacement, so concurrent writers
// serialize and exactly one writer of a version succeeds
// (component-operator-notifications invariant 3).
func (m *volatileMemory) PutNotificationPreferences(_ context.Context, userID string, expectedVersion int64, prefs NotificationPreferences) (NotificationPreferences, error) {
	if err := RequireNotificationUser(userID); err != nil {
		return NotificationPreferences{}, err
	}
	if err := RequireNotificationVersion(expectedVersion); err != nil {
		return NotificationPreferences{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.notificationState.preferences[userID]
	if current.Version != expectedVersion {
		return NotificationPreferences{}, ErrVersionConflict
	}
	saved, err := SavedNotificationPreferences(prefs, current.Version+1, time.Now())
	if err != nil {
		return NotificationPreferences{}, err
	}
	m.notificationState.preferences[userID] = saved
	return CloneNotificationPreferences(saved), nil
}

// InsertNotificationDigestEntry implements NotificationStore. The exact
// user and source pair decides a duplicate. An ID that another entry
// already holds is an error, not a duplicate.
func (m *volatileMemory) InsertNotificationDigestEntry(_ context.Context, entry NotificationDigestEntry) (bool, error) {
	prepared, err := PrepareNotificationDigestEntry(entry)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := &m.notificationState
	source := notificationDigestSourceKey{prepared.UserID, prepared.SourceEventKey}
	if _, exists := state.sources[source]; exists {
		return false, nil
	}
	if _, taken := state.entries[prepared.ID]; taken {
		return false, fmt.Errorf("digest entry ID %s is already in use", prepared.ID)
	}
	state.entries[prepared.ID] = prepared
	state.sources[source] = prepared.ID
	return true, nil
}

// ListDueNotificationDigestEntries implements NotificationStore.
func (m *volatileMemory) ListDueNotificationDigestEntries(_ context.Context, userID string, now time.Time) ([]NotificationDigestEntry, error) {
	if err := RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	now = NotificationTime(now)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var due []NotificationDigestEntry
	for _, entry := range m.notificationState.entries {
		if entry.UserID == userID && entry.DeliveredAt == nil && !entry.DeliverAfter.After(now) {
			due = append(due, CloneNotificationDigestEntry(entry))
		}
	}
	slices.SortFunc(due, func(a, b NotificationDigestEntry) int {
		if c := a.DeliverAfter.Compare(b.DeliverAfter); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return due, nil
}

// MarkNotificationDigestEntriesDelivered implements NotificationStore. One
// mutex hold checks and marks, so overlapping callers receive disjoint IDs.
func (m *volatileMemory) MarkNotificationDigestEntriesDelivered(_ context.Context, userID string, entryIDs []string, deliveredAt time.Time) ([]string, error) {
	if err := RequireNotificationUser(userID); err != nil {
		return nil, err
	}
	ids := NotificationDigestEntryIDs(entryIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	at := NotificationTime(deliveredAt)
	m.mu.Lock()
	defer m.mu.Unlock()
	var marked []string
	for _, id := range ids {
		entry, ok := m.notificationState.entries[id]
		if !ok || entry.UserID != userID || entry.DeliveredAt != nil {
			continue
		}
		delivered := at
		entry.DeliveredAt = &delivered
		m.notificationState.entries[id] = entry
		marked = append(marked, id)
	}
	return marked, nil
}

// ListNotificationRecipients implements NotificationStore: the workspace's
// bound members whose accounts are active, ordered by user ID. An archived
// workspace has no recipients, because it sends no mail.
func (m *volatileMemory) ListNotificationRecipients(_ context.Context, workspaceID string) ([]NotificationRecipient, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var recipients []NotificationRecipient
	for key, binding := range m.memberships {
		if key.workspace != workspaceID || m.archivedLocked(workspaceID) {
			continue
		}
		user, ok := m.users[key.id]
		if !ok || user.Status != "active" {
			continue
		}
		recipients = append(recipients, NotificationRecipient{UserID: key.id, Email: user.Email, Role: binding.Role})
	}
	slices.SortFunc(recipients, func(a, b NotificationRecipient) int { return strings.Compare(a.UserID, b.UserID) })
	return recipients, nil
}

// GetTaskSubscription implements NotificationStore. A person with no row
// reads false and nothing is written.
func (m *volatileMemory) GetTaskSubscription(_ context.Context, workspaceID, taskID, userID string) (TaskSubscription, bool, error) {
	if err := RequireTaskSubscriptionKey(workspaceID, taskID, userID); err != nil {
		return TaskSubscription{}, false, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	subscription, ok := m.notificationState.subscriptions[taskSubscriptionKey{workspaceID, taskID, userID}]
	return subscription, ok, nil
}

// ListTaskSubscriptions implements NotificationStore: every explicit row of
// one task, both states, ordered by user ID.
func (m *volatileMemory) ListTaskSubscriptions(_ context.Context, workspaceID, taskID string) ([]TaskSubscription, error) {
	if err := RequireTaskSubscriptionTaskKey(workspaceID, taskID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var subscriptions []TaskSubscription
	for key, subscription := range m.notificationState.subscriptions {
		if key.workspaceID == workspaceID && key.taskID == taskID {
			subscriptions = append(subscriptions, subscription)
		}
	}
	slices.SortFunc(subscriptions, func(a, b TaskSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return subscriptions, nil
}

// SetTaskSubscription implements NotificationStore. One mutex hold replaces
// the row, so concurrent callers leave one row for the key.
func (m *volatileMemory) SetTaskSubscription(_ context.Context, workspaceID, taskID, userID, state string, at time.Time) (TaskSubscription, error) {
	subscription, err := PrepareTaskSubscription(workspaceID, taskID, userID, state, at)
	if err != nil {
		return TaskSubscription{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notificationState.subscriptions[taskSubscriptionKey{workspaceID, taskID, userID}] = subscription
	return subscription, nil
}

// EnsureTaskSubscription implements NotificationStore. One mutex hold
// checks and writes, so the check and the write are one atomic step.
func (m *volatileMemory) EnsureTaskSubscription(_ context.Context, workspaceID, taskID, userID string, overrideUnsubscribed bool, at time.Time) error {
	subscription, err := PrepareTaskSubscription(workspaceID, taskID, userID, TaskSubscriptionSubscribed, at)
	if err != nil {
		return err
	}
	key := taskSubscriptionKey{workspaceID, taskID, userID}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.notificationState.subscriptions[key]
	if !exists || (overrideUnsubscribed && current.State == TaskSubscriptionUnsubscribed) {
		m.notificationState.subscriptions[key] = subscription
	}
	return nil
}

var _ NotificationStoreInspector = (*volatileMemory)(nil)

// NotificationPreferencesRowExists implements NotificationStoreInspector.
// The volatile backend stores a set only on a successful write.
func (m *volatileMemory) NotificationPreferencesRowExists(_ context.Context, userID string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.notificationState.preferences[userID]
	return ok, nil
}

// NotificationDigestEntry implements NotificationStoreInspector.
func (m *volatileMemory) NotificationDigestEntry(_ context.Context, userID, entryID string) (NotificationDigestEntry, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.notificationState.entries[entryID]
	if !ok || entry.UserID != userID {
		return NotificationDigestEntry{}, false, nil
	}
	return CloneNotificationDigestEntry(entry), true, nil
}
