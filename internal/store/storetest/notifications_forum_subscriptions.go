package storetest

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runForumSubscriptions holds every backend to the Forum thread subscription
// contract (component-operator-notifications v5, Public surfaces:
// forum_thread_subscriptions, invariant 18, and Verification: Forum;
// req-operator-notifications AC-6.1; DEC-171(6)):
//
//   - a person with no row reads false, and reads write nothing;
//   - Set records and replaces either state with a normalized time, and
//     returns the row it wrote;
//   - List reads both states of one thread only, ordered by user ID, and a
//     key of another workspace or thread reads nothing;
//   - Ensure inserts subscribed only when no row exists and never changes a
//     stored row of either state;
//   - every key and state is checked the same way on every backend, at the
//     exact bound, one under, and one over;
//   - concurrent Ensure and Set calls leave one row per key, and an explicit
//     unsubscribe wins in either order;
//   - one person's writes never change another person's row.
//
// Every failure message holds a fixed label, a count, or a boolean.
func runForumSubscriptions(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, forumFixture)
	}{
		{"GetMissing", runForumSubscriptionGetMissing},
		{"SetAndGet", runForumSubscriptionSetAndGet},
		{"Keys", runForumSubscriptionKeys},
		{"ListThread", runForumSubscriptionListThread},
		{"Ensure", runForumSubscriptionEnsure},
		{"ConcurrentEnsureAndSet", runForumSubscriptionConcurrent},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, newForumFixture(t, factory)) })
	}
}

func forumSubscriptionTime(offset time.Duration) time.Time {
	return time.Date(2026, 12, 13, 9, 15, 30, 987654321, time.FixedZone("west", -5*60*60)).Add(offset)
}

func wantForumSubscription(t *testing.T, label string, got store.ForumThreadSubscription, held bool, workspaceID, threadID, userID, state string, at time.Time) {
	t.Helper()
	if !held || got.WorkspaceID != workspaceID || got.ThreadID != threadID || got.UserID != userID || got.State != state ||
		!got.UpdatedAt.Equal(store.NotificationTime(at)) || got.UpdatedAt.Location() != time.UTC || got.UpdatedAt.Nanosecond()%1000 != 0 {
		t.Fatalf("%s: held=%t keys match=%t state match=%t time match=%t", label, held,
			got.WorkspaceID == workspaceID && got.ThreadID == threadID && got.UserID == userID, got.State == state, got.UpdatedAt.Equal(store.NotificationTime(at)))
	}
}

func forumSubscriptionRows(t *testing.T, f forumFixture, ctx context.Context, label, workspaceID, threadID string) []store.ForumThreadSubscription {
	t.Helper()
	rows, err := f.Backend.ListForumThreadSubscriptions(ctx, workspaceID, threadID)
	if err != nil {
		t.Fatalf("%s: unexpected error (refusal=%t)", label, errors.Is(err, store.ErrRefusal))
	}
	for i := 1; i < len(rows); i++ {
		if rows[i-1].UserID >= rows[i].UserID {
			t.Fatalf("%s: rows not in strictly ascending user ID order", label)
		}
	}
	return rows
}

func runForumSubscriptionGetMissing(t *testing.T, f forumFixture) {
	thread := f.thread(t, f.person, "Missing", store.ForumThreadInput{}).Thread
	for range 2 {
		_, held, err := f.Backend.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator)
		requireOK(t, err)
		if held {
			t.Fatal("missing row: held=true")
		}
	}
	if rows := forumSubscriptionRows(t, f, f.person, "rows after reads", f.Workspace, thread.ID); len(rows) != 0 {
		t.Fatalf("rows after reads: count=%d, want 0", len(rows))
	}
}

func runForumSubscriptionSetAndGet(t *testing.T, f forumFixture) {
	st := f.Backend
	thread := f.thread(t, f.person, "Set", store.ForumThreadInput{}).Thread
	first := forumSubscriptionTime(0)
	saved, err := st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionUnsubscribed, first)
	requireOK(t, err)
	wantForumSubscription(t, "first set reply", saved, true, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionUnsubscribed, first)
	got, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "read after first set", got, held, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionUnsubscribed, first)

	// A repeat of the same state is a replacement, not a second row.
	second := forumSubscriptionTime(time.Minute)
	for _, state := range []string{store.ForumSubscriptionSubscribed, store.ForumSubscriptionSubscribed} {
		saved, err = st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, state, second)
		requireOK(t, err)
		wantForumSubscription(t, "replacement reply", saved, true, f.Workspace, thread.ID, f.operator, state, second)
	}
	got, held, err = st.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "read after replacement", got, held, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionSubscribed, second)
	if rows := forumSubscriptionRows(t, f, f.person, "rows after repeats", f.Workspace, thread.ID); len(rows) != 1 {
		t.Fatalf("rows after repeats: count=%d, want 1", len(rows))
	}

	// One person's write never changes another person's row.
	_, err = st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.member, store.ForumSubscriptionUnsubscribed, second)
	requireOK(t, err)
	got, held, err = st.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "operator after the member's write", got, held, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionSubscribed, second)
}

// runForumSubscriptionKeys checks every key and the state on every method:
// the exact bound, one under, and one over, a blank, padded, or NUL value,
// an unknown state, and a zero time. A refused write changes nothing.
func runForumSubscriptionKeys(t *testing.T, f forumFixture) {
	st := f.Backend
	thread := f.thread(t, f.person, "Keys", store.ForumThreadInput{}).Thread
	at := forumSubscriptionTime(0)
	_, err := st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionSubscribed, at)
	requireOK(t, err)

	type key struct{ label, workspaceID, threadID, userID string }
	refused := []key{
		{"blank workspace", "", thread.ID, f.operator},
		{"padded workspace", f.Workspace + " ", thread.ID, f.operator},
		{"workspace over 255 bytes", strings.Repeat("w", 256), thread.ID, f.operator},
		{"blank thread", f.Workspace, "", f.operator},
		{"padded thread", f.Workspace, " " + thread.ID, f.operator},
		{"NUL thread", f.Workspace, thread.ID + "\x00", f.operator},
		{"thread over 128 bytes", f.Workspace, strings.Repeat("t", store.ForumIDMaxBytes+1), f.operator},
		{"blank user", f.Workspace, thread.ID, ""},
		{"padded user", f.Workspace, thread.ID, f.operator + " "},
		{"user over 255 bytes", f.Workspace, thread.ID, strings.Repeat("u", 256)},
	}
	for _, k := range refused {
		if _, _, err := st.GetForumThreadSubscription(f.person, k.workspaceID, k.threadID, k.userID); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("get with %s: refused=%t", k.label, errors.Is(err, store.ErrRefusal))
		}
		if _, err := st.SetForumThreadSubscription(f.person, k.workspaceID, k.threadID, k.userID, store.ForumSubscriptionUnsubscribed, at); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("set with %s: refused=%t", k.label, errors.Is(err, store.ErrRefusal))
		}
		if err := st.EnsureForumThreadSubscription(f.person, k.workspaceID, k.threadID, k.userID, at); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("ensure with %s: refused=%t", k.label, errors.Is(err, store.ErrRefusal))
		}
		if k.userID == f.operator {
			if _, err := st.ListForumThreadSubscriptions(f.person, k.workspaceID, k.threadID); !errors.Is(err, store.ErrRefusal) {
				t.Fatalf("list with %s: refused=%t", k.label, errors.Is(err, store.ErrRefusal))
			}
		}
	}
	for _, state := range []string{"", "Subscribed", "assigned_to_me", "subscribed "} {
		if _, err := st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, state, at); !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("set with an unknown state: refused=%t", errors.Is(err, store.ErrRefusal))
		}
	}
	if _, err := st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionUnsubscribed, time.Time{}); !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("set with a zero time: refused=%t", errors.Is(err, store.ErrRefusal))
	}
	if err := st.EnsureForumThreadSubscription(f.person, f.Workspace, thread.ID, f.member, time.Time{}); !errors.Is(err, store.ErrRefusal) {
		t.Fatalf("ensure with a zero time: refused=%t", errors.Is(err, store.ErrRefusal))
	}
	got, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "read after refused writes", got, held, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionSubscribed, at)
	if rows := forumSubscriptionRows(t, f, f.person, "rows after refused writes", f.Workspace, thread.ID); len(rows) != 1 {
		t.Fatalf("rows after refused writes: count=%d, want 1", len(rows))
	}

	// The bound is a fit at exactly 128 and 127 bytes: such a key is
	// accepted, reads no row, and lists nothing. Neither names a stored
	// thread, so no write is tried on a backend that checks references.
	for _, length := range []int{store.ForumIDMaxBytes, store.ForumIDMaxBytes - 1} {
		threadID := strings.Repeat("t", length)
		if _, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, threadID, f.operator); err != nil || held {
			t.Fatalf("get with a %d-byte thread ID: held=%t refused=%t", length, held, errors.Is(err, store.ErrRefusal))
		}
		if rows := forumSubscriptionRows(t, f, f.person, "list at the thread bound", f.Workspace, threadID); len(rows) != 0 {
			t.Fatalf("list with a %d-byte thread ID: count=%d", length, len(rows))
		}
	}
	for _, length := range []int{255, 254} {
		if _, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, thread.ID, strings.Repeat("u", length)); err != nil || held {
			t.Fatalf("get with a %d-byte user ID: held=%t refused=%t", length, held, errors.Is(err, store.ErrRefusal))
		}
		if _, held, err := st.GetForumThreadSubscription(f.person, strings.Repeat("w", length), thread.ID, f.operator); err != nil || held {
			t.Fatalf("get with a %d-byte workspace ID: held=%t refused=%t", length, held, errors.Is(err, store.ErrRefusal))
		}
	}
}

func runForumSubscriptionListThread(t *testing.T, f forumFixture) {
	st := f.Backend
	here := f.thread(t, f.person, "Here", store.ForumThreadInput{}).Thread
	there := f.thread(t, f.person, "There", store.ForumThreadInput{}).Thread
	other := f.otherWorkspace(t, "forum-subscriptions")
	f.grant(t, other, f.member, f.email(t, f.member), core.WorkspaceRoleExecutor)
	foreign := f.thread(t, f.in(f.person, other), "Foreign", store.ForumThreadInput{}).Thread
	at := forumSubscriptionTime(0)
	for _, write := range []struct{ workspaceID, threadID, userID, state string }{
		{f.Workspace, here.ID, f.operator, store.ForumSubscriptionUnsubscribed},
		{f.Workspace, here.ID, f.member, store.ForumSubscriptionSubscribed},
		{f.Workspace, there.ID, f.operator, store.ForumSubscriptionSubscribed},
		{other, foreign.ID, f.member, store.ForumSubscriptionSubscribed},
	} {
		_, err := st.SetForumThreadSubscription(f.in(f.person, write.workspaceID), write.workspaceID, write.threadID, write.userID, write.state, at)
		requireOK(t, err)
	}
	rows := forumSubscriptionRows(t, f, f.person, "thread rows", f.Workspace, here.ID)
	if len(rows) != 2 {
		t.Fatalf("thread rows: count=%d, want 2", len(rows))
	}
	states := map[string]string{}
	for _, row := range rows {
		if row.WorkspaceID != f.Workspace || row.ThreadID != here.ID {
			t.Fatal("thread rows: a row of another workspace or thread is listed")
		}
		states[row.UserID] = row.State
	}
	if states[f.operator] != store.ForumSubscriptionUnsubscribed || states[f.member] != store.ForumSubscriptionSubscribed {
		t.Fatal("thread rows: the states differ from the writes")
	}
	if rows := forumSubscriptionRows(t, f, f.person, "other thread rows", f.Workspace, there.ID); len(rows) != 1 || rows[0].UserID != f.operator {
		t.Fatalf("other thread rows: count=%d", len(rows))
	}
	// A thread named under the wrong workspace reads nothing.
	if rows := forumSubscriptionRows(t, f, f.person, "thread under the other workspace", other, here.ID); len(rows) != 0 {
		t.Fatalf("thread under the other workspace: count=%d", len(rows))
	}
	if rows := forumSubscriptionRows(t, f, f.person, "foreign thread under this workspace", f.Workspace, foreign.ID); len(rows) != 0 {
		t.Fatalf("foreign thread under this workspace: count=%d", len(rows))
	}
	if _, held, err := st.GetForumThreadSubscription(f.person, other, here.ID, f.operator); err != nil || held {
		t.Fatalf("operator on the other workspace key: held=%t", held)
	}
	if rows := forumSubscriptionRows(t, f, f.in(f.person, other), "foreign rows", other, foreign.ID); len(rows) != 1 || rows[0].WorkspaceID != other || rows[0].UserID != f.member {
		t.Fatalf("foreign rows: count=%d", len(rows))
	}
}

func runForumSubscriptionEnsure(t *testing.T, f forumFixture) {
	st := f.Backend
	at := forumSubscriptionTime(0)
	later := at.Add(time.Hour)

	absent := f.thread(t, f.person, "Absent", store.ForumThreadInput{}).Thread
	requireOK(t, st.EnsureForumThreadSubscription(f.person, f.Workspace, absent.ID, f.operator, at))
	got, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, absent.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "ensure on an absent row", got, held, f.Workspace, absent.ID, f.operator, store.ForumSubscriptionSubscribed, at)
	// A replay changes neither the state nor the time, and adds no row.
	requireOK(t, st.EnsureForumThreadSubscription(f.person, f.Workspace, absent.ID, f.operator, later))
	got, held, err = st.GetForumThreadSubscription(f.person, f.Workspace, absent.ID, f.operator)
	requireOK(t, err)
	wantForumSubscription(t, "ensure replay", got, held, f.Workspace, absent.ID, f.operator, store.ForumSubscriptionSubscribed, at)
	if rows := forumSubscriptionRows(t, f, f.person, "rows after ensures", f.Workspace, absent.ID); len(rows) != 1 {
		t.Fatalf("rows after ensures: count=%d, want 1", len(rows))
	}

	// A stored unsubscribe is never changed by an automatic subscription.
	optedOut := f.thread(t, f.person, "Opted out", store.ForumThreadInput{}).Thread
	_, err = st.SetForumThreadSubscription(f.person, f.Workspace, optedOut.ID, f.member, store.ForumSubscriptionUnsubscribed, at)
	requireOK(t, err)
	requireOK(t, st.EnsureForumThreadSubscription(f.person, f.Workspace, optedOut.ID, f.member, later))
	got, held, err = st.GetForumThreadSubscription(f.person, f.Workspace, optedOut.ID, f.member)
	requireOK(t, err)
	wantForumSubscription(t, "ensure on an unsubscribed row", got, held, f.Workspace, optedOut.ID, f.member, store.ForumSubscriptionUnsubscribed, at)
	// The ensure of one person writes no row for another.
	if _, held, err := st.GetForumThreadSubscription(f.person, f.Workspace, optedOut.ID, f.operator); err != nil || held {
		t.Fatalf("operator after the member's ensure: held=%t", held)
	}
}

// runForumSubscriptionConcurrent races automatic subscriptions against an
// explicit unsubscribe on one key. Whatever the order, one row remains, and
// because Ensure only inserts and Set always replaces, the explicit
// unsubscribe is the final state.
func runForumSubscriptionConcurrent(t *testing.T, f forumFixture) {
	st := f.Backend
	thread := f.thread(t, f.person, "Race", store.ForumThreadInput{}).Thread
	const writers = 8
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed int
	)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			at := forumSubscriptionTime(time.Duration(i) * time.Second)
			var err error
			if i%4 == 3 {
				_, err = st.SetForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, store.ForumSubscriptionUnsubscribed, at)
			} else {
				err = st.EnsureForumThreadSubscription(f.person, f.Workspace, thread.ID, f.operator, at)
			}
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if failed != 0 {
		t.Fatalf("concurrent writers: %d of %d failed", failed, writers)
	}
	rows := forumSubscriptionRows(t, f, f.person, "rows after concurrent writers", f.Workspace, thread.ID)
	if len(rows) != 1 || rows[0].UserID != f.operator {
		t.Fatalf("rows after concurrent writers: count=%d, want 1", len(rows))
	}
	if rows[0].State != store.ForumSubscriptionUnsubscribed {
		t.Fatal("rows after concurrent writers: an automatic subscription replaced the explicit unsubscribe")
	}
}
