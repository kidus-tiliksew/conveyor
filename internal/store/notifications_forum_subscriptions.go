package store

import (
	"context"
	"strings"
	"time"
)

// ForumSubscriptionStore keeps each person's explicit subscription state on
// one Forum thread (component-operator-notifications v5, Public surfaces:
// forum_thread_subscriptions, and invariant 18; req-operator-notifications
// AC-6.1; DEC-171(6)).
//
// GetForumThreadSubscription reports false, with no write, when the person
// holds no row; the caller reads that as unsubscribed.
// ListForumThreadSubscriptions returns every explicit row of one thread,
// both states, ordered by user ID. SetForumThreadSubscription records an
// explicit state, replacing an earlier one, and returns the row it wrote.
// EnsureForumThreadSubscription records subscribed only when the person
// holds no row: it never changes a stored row, so a stored unsubscribed
// stays and a subscribed row keeps its update time. Each Set and Ensure is
// one atomic statement, so concurrent callers never make two rows for one
// key, and an explicit unsubscribe wins in either order against an
// automatic subscription. No method takes the person from a request: the
// caller passes the credential's owner or a committed post's recorded and
// resolved people.
type ForumSubscriptionStore interface {
	GetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string) (ForumThreadSubscription, bool, error)
	ListForumThreadSubscriptions(ctx context.Context, workspaceID, threadID string) ([]ForumThreadSubscription, error)
	SetForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID, state string, at time.Time) (ForumThreadSubscription, error)
	EnsureForumThreadSubscription(ctx context.Context, workspaceID, threadID, userID string, at time.Time) error
}

// The two explicit Forum thread subscription states
// (component-operator-notifications v5, Public surfaces).
const (
	ForumSubscriptionSubscribed   = "subscribed"
	ForumSubscriptionUnsubscribed = "unsubscribed"
)

// maxForumSubscriptionUserKeyBytes bounds the workspace and user IDs of a
// Forum thread subscription to SingleStore's VARCHAR(255) key columns. The
// thread ID takes the Forum path ID bound, ForumIDMaxBytes, which is the
// thread table's own bound. Every backend applies both.
const maxForumSubscriptionUserKeyBytes = 255

// ForumThreadSubscription is one person's explicit subscription state on one
// Forum thread.
type ForumThreadSubscription struct {
	WorkspaceID string
	ThreadID    string
	UserID      string
	State       string
	UpdatedAt   time.Time
}

// RequireForumThreadSubscriptionKey refuses a workspace, thread, or user ID
// that no stored row can hold the same way on every backend: a blank ID, an
// ID with surrounding white space, which SingleStore's binary collation
// would match with its trailing space removed, an ID with a NUL character,
// which PostgreSQL text cannot hold, and an ID over its key bound.
func RequireForumThreadSubscriptionKey(workspaceID, threadID, userID string) error {
	if err := RequireForumThreadSubscriptionThreadKey(workspaceID, threadID); err != nil {
		return err
	}
	return requireForumSubscriptionID("user", userID, maxForumSubscriptionUserKeyBytes)
}

// RequireForumThreadSubscriptionThreadKey applies the rule of
// RequireForumThreadSubscriptionKey to the workspace and thread of a read
// that names no person.
func RequireForumThreadSubscriptionThreadKey(workspaceID, threadID string) error {
	if err := requireForumSubscriptionID("workspace", workspaceID, maxForumSubscriptionUserKeyBytes); err != nil {
		return err
	}
	return requireForumSubscriptionID("thread", threadID, ForumIDMaxBytes)
}

func requireForumSubscriptionID(name, value string, limit int) error {
	if value == "" || value != strings.TrimSpace(value) || strings.ContainsRune(value, 0) || len(value) > limit {
		return Refusef("a Forum thread subscription %s ID must be 1 to %d bytes with no surrounding space or NUL character", name, limit)
	}
	return nil
}

// PrepareForumThreadSubscription checks a Set or Ensure call and returns the
// row every backend stores: the closed state and the time in UTC at
// microsecond precision.
func PrepareForumThreadSubscription(workspaceID, threadID, userID, state string, at time.Time) (ForumThreadSubscription, error) {
	if err := RequireForumThreadSubscriptionKey(workspaceID, threadID, userID); err != nil {
		return ForumThreadSubscription{}, err
	}
	if state != ForumSubscriptionSubscribed && state != ForumSubscriptionUnsubscribed {
		return ForumThreadSubscription{}, Refusef("a Forum thread subscription state must be subscribed or unsubscribed")
	}
	if at.IsZero() {
		return ForumThreadSubscription{}, Refusef("a Forum thread subscription requires its update time")
	}
	return ForumThreadSubscription{WorkspaceID: workspaceID, ThreadID: threadID, UserID: userID, State: state, UpdatedAt: NotificationTime(at)}, nil
}
