package notifications

// Routing of committed events (req-operator-notifications AC-2.1, AC-2.2,
// AC-2.4, AC-3.1, AC-3.2, AC-3.3; component-operator-notifications
// invariants 4 to 8, 11, and 14). Failure messages print fixed labels and
// counts, never an address.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

type enqueued struct {
	workspace, kind, key string
	args                 any
	maxAttempts          int
	scheduledAt          time.Time
}

// fakeStore is a counting NotificationStore and IdentityReader. It keeps
// task subscription rows by workspace, task, and user, counts subscription
// list reads, and logs each subscription read and write in order (ops).
type fakeStore struct {
	mu            sync.Mutex
	calls         int
	prefs         map[string]store.NotificationPreferences
	recipients    map[string][]store.NotificationRecipient
	members       map[string]core.WorkspaceRole // workspace + "/" + user
	inactive      map[string]bool
	entries       []store.NotificationDigestEntry
	subscriptions map[string]string // workspace + "/" + task + "/" + user
	subListCalls  int
	ops           []string
	identityErr   error
	listErr       error
	markErr       error
	insertErr     error
	subListErr    error
	ensureErr     error
	// Forum thread subscriptions: rows by workspace, thread, and user, the
	// subscriber read count, and the injected failures.
	forumSubs        map[string]string // workspace + "/" + thread + "/" + user
	forumListCalls   int
	forumListErr     error
	forumEnsureErr   map[string]error // by user
	forumEnsureCalls []string
}

func newFakeStore() *fakeStore {
	return &fakeStore{prefs: map[string]store.NotificationPreferences{}, recipients: map[string][]store.NotificationRecipient{}, members: map[string]core.WorkspaceRole{}, inactive: map[string]bool{}, subscriptions: map[string]string{},
		forumSubs: map[string]string{}, forumEnsureErr: map[string]error{}}
}

// forumSubscribe stores an explicit Forum thread subscription row.
func (f *fakeStore) forumSubscribe(workspace, thread, user, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forumSubs[workspace+"/"+thread+"/"+user] = state
}

func (f *fakeStore) forumSubscription(workspace, thread, user string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.forumSubs[workspace+"/"+thread+"/"+user]
}

// Routing reads only ListForumThreadSubscriptions; the automatic
// subscriptions write only EnsureForumThreadSubscription. Get and Set fail
// if a test reaches them.
func (f *fakeStore) GetForumThreadSubscription(context.Context, string, string, string) (store.ForumThreadSubscription, bool, error) {
	return store.ForumThreadSubscription{}, false, errors.New("not used")
}

func (f *fakeStore) SetForumThreadSubscription(context.Context, string, string, string, string, time.Time) (store.ForumThreadSubscription, error) {
	return store.ForumThreadSubscription{}, errors.New("not used")
}

func (f *fakeStore) ListForumThreadSubscriptions(_ context.Context, workspaceID, threadID string) ([]store.ForumThreadSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.forumListCalls++
	f.ops = append(f.ops, "forum list "+workspaceID+"/"+threadID)
	if f.forumListErr != nil {
		return nil, f.forumListErr
	}
	var out []store.ForumThreadSubscription
	for key, state := range f.forumSubs {
		parts := strings.SplitN(key, "/", 3)
		if parts[0] == workspaceID && parts[1] == threadID {
			out = append(out, store.ForumThreadSubscription{WorkspaceID: parts[0], ThreadID: parts[1], UserID: parts[2], State: state})
		}
	}
	slices.SortFunc(out, func(a, b store.ForumThreadSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return out, nil
}

func (f *fakeStore) EnsureForumThreadSubscription(_ context.Context, workspaceID, threadID, userID string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "forum ensure "+workspaceID+"/"+threadID+"/"+userID)
	f.forumEnsureCalls = append(f.forumEnsureCalls, userID)
	if err := f.forumEnsureErr[userID]; err != nil {
		return err
	}
	key := workspaceID + "/" + threadID + "/" + userID
	if f.forumSubs[key] == "" {
		f.forumSubs[key] = store.ForumSubscriptionSubscribed
	}
	return nil
}

// subscribe stores an explicit subscription row.
func (f *fakeStore) subscribe(workspace, task, user, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscriptions[workspace+"/"+task+"/"+user] = state
}

func (f *fakeStore) subscription(workspace, task, user string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscriptions[workspace+"/"+task+"/"+user]
}

func (f *fakeStore) member(workspace, user, email string, role core.WorkspaceRole) {
	f.members[workspace+"/"+user] = role
	f.recipients[workspace] = append(f.recipients[workspace], store.NotificationRecipient{UserID: user, Email: email, Role: role})
}

func (f *fakeStore) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func (f *fakeStore) GetNotificationPreferences(_ context.Context, userID string) (store.NotificationPreferences, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.prefs[userID], nil
}

func (f *fakeStore) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, errors.New("not used")
}

func (f *fakeStore) InsertNotificationDigestEntry(_ context.Context, entry store.NotificationDigestEntry) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.insertErr != nil {
		return false, f.insertErr
	}
	for _, stored := range f.entries {
		if stored.UserID == entry.UserID && stored.SourceEventKey == entry.SourceEventKey {
			return false, nil
		}
	}
	f.entries = append(f.entries, entry)
	return true, nil
}

func (f *fakeStore) ListDueNotificationDigestEntries(_ context.Context, userID string, now time.Time) ([]store.NotificationDigestEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []store.NotificationDigestEntry
	for _, entry := range f.entries {
		if entry.UserID == userID && entry.DeliveredAt == nil && !entry.DeliverAfter.After(now) {
			out = append(out, entry)
		}
	}
	return out, nil
}

func (f *fakeStore) MarkNotificationDigestEntriesDelivered(_ context.Context, userID string, ids []string, at time.Time) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.markErr != nil {
		return nil, f.markErr
	}
	var marked []string
	for i := range f.entries {
		if f.entries[i].UserID == userID && f.entries[i].DeliveredAt == nil && slices.Contains(ids, f.entries[i].ID) {
			delivered := at
			f.entries[i].DeliveredAt = &delivered
			marked = append(marked, f.entries[i].ID)
		}
	}
	return marked, nil
}

func (f *fakeStore) ListNotificationRecipients(_ context.Context, workspaceID string) ([]store.NotificationRecipient, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	var out []store.NotificationRecipient
	for _, recipient := range f.recipients[workspaceID] {
		if !f.inactive[recipient.UserID] {
			out = append(out, recipient)
		}
	}
	return out, nil
}

// Routing reads only ListTaskSubscriptions; the automatic subscriptions
// write only EnsureTaskSubscription. Get and Set fail if a test reaches them.
func (f *fakeStore) GetTaskSubscription(context.Context, string, string, string) (store.TaskSubscription, bool, error) {
	return store.TaskSubscription{}, false, errors.New("not used")
}

func (f *fakeStore) ListTaskSubscriptions(_ context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.subListCalls++
	f.ops = append(f.ops, "list "+workspaceID+"/"+taskID)
	if f.subListErr != nil {
		return nil, f.subListErr
	}
	var out []store.TaskSubscription
	for key, state := range f.subscriptions {
		parts := strings.SplitN(key, "/", 3)
		if parts[0] == workspaceID && parts[1] == taskID {
			out = append(out, store.TaskSubscription{WorkspaceID: parts[0], TaskID: parts[1], UserID: parts[2], State: state})
		}
	}
	slices.SortFunc(out, func(a, b store.TaskSubscription) int { return strings.Compare(a.UserID, b.UserID) })
	return out, nil
}

func (f *fakeStore) SetTaskSubscription(context.Context, string, string, string, string, time.Time) (store.TaskSubscription, error) {
	return store.TaskSubscription{}, errors.New("not used")
}

func (f *fakeStore) EnsureTaskSubscription(_ context.Context, workspaceID, taskID, userID string, override bool, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, fmt.Sprintf("ensure %s/%s/%s override=%t", workspaceID, taskID, userID, override))
	if f.ensureErr != nil {
		return f.ensureErr
	}
	key := workspaceID + "/" + taskID + "/" + userID
	switch f.subscriptions[key] {
	case "":
		f.subscriptions[key] = store.TaskSubscriptionSubscribed
	case store.TaskSubscriptionUnsubscribed:
		if override {
			f.subscriptions[key] = store.TaskSubscriptionSubscribed
		}
	}
	return nil
}

func (f *fakeStore) GetCallerIdentity(_ context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.identityErr != nil {
		return core.CallerIdentity{}, f.identityErr
	}
	if f.inactive[userID] {
		return core.CallerIdentity{}, store.ErrNotFound
	}
	identity := core.CallerIdentity{ID: userID, Email: userID + "@example.test"}
	if workspaceID == "" {
		return identity, nil
	}
	role, ok := f.members[workspaceID+"/"+userID]
	if !ok {
		return core.CallerIdentity{}, store.ErrNotFound
	}
	identity.Role = role
	return identity, nil
}

func (f *fakeStore) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return core.Workspace{ID: id, Name: "Name of " + id}, nil
}

// fakeQueue collapses an enqueue while a job of the same kind, workspace,
// and key is active, as logqueue does.
type fakeQueue struct {
	mu     sync.Mutex
	jobs   []enqueued
	active map[string]bool
	err    error
}

func (q *fakeQueue) enqueue(_ context.Context, workspace, kind, key string, args any, maxAttempts int, _, scheduledAt time.Time) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return false, q.err
	}
	if q.active == nil {
		q.active = map[string]bool{}
	}
	id := workspace + "|" + kind + "|" + key
	if q.active[id] {
		return false, nil
	}
	q.active[id] = true
	q.jobs = append(q.jobs, enqueued{workspace: workspace, kind: kind, key: key, args: args, maxAttempts: maxAttempts, scheduledAt: scheduledAt})
	return true, nil
}

func (q *fakeQueue) complete() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.active = nil
}

func (q *fakeQueue) ofKind(kind string) []enqueued {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []enqueued
	for _, job := range q.jobs {
		if job.kind == kind {
			out = append(out, job)
		}
	}
	return out
}

var testNow = time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC)

func newTestService(st *fakeStore, q *fakeQueue) (*Router, *[]string) {
	var logs []string
	var mu sync.Mutex
	clock := testNow
	return &Router{
		Store: st, ForumSubscriptions: st, Identities: st, MailEnabled: true, PublicURL: "https://conveyor.example.test/",
		Enqueue: q.enqueue,
		Now:     func() time.Time { return clock },
		Logf: func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, format)
		},
	}, &logs
}

func taskApproval(workspace string) Event {
	return Event{WorkspaceID: workspace, Key: TaskEventKey("t1", "plan_approval", "event-7"), Category: CategoryApprovals,
		SubjectType: SubjectTask, SubjectID: "t1", Title: "Add a thing", Summary: "A plan waits for your approval.", TargetPath: TaskPath(workspace, "t1")}
}

func savedPrefs(mode map[string]string, scope string, overrides map[string]string) store.NotificationPreferences {
	return store.NotificationPreferences{Version: 1, Categories: mode, DefaultTaskScope: scope, DigestCadence: CadenceHourly, DigestUTCHour: 0, WorkspaceTaskScopes: overrides}
}

func allModes(mode string) map[string]string {
	out := map[string]string{}
	for _, category := range Categories {
		out[category] = mode
	}
	return out
}

func TestNotifyRoutingTable(t *testing.T) {
	cases := []struct {
		label     string
		setup     func(*fakeStore)
		event     func() Event
		immediate int
		digest    int
	}{
		{"unsaved operator gets an immediate approval of a subscribed task", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
		}, func() Event { return taskApproval("ws") }, 1, 0},
		{"unsaved operator gets no approval of a task another person subscribed to", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.subscribe("ws", "t1", "other", store.TaskSubscriptionSubscribed)
		}, func() Event { return taskApproval("ws") }, 0, 0},
		{"unsaved operator gets no approval of a task with no subscription row", func(st *fakeStore) { st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event { return taskApproval("ws") }, 0, 0},
		{"unsaved viewer gets nothing", func(st *fakeStore) { st.member("ws", "v", "v@example.test", core.WorkspaceRoleViewer) }, func() Event { return taskApproval("ws") }, 0, 0},
		{"unsaved operator gets feedback in the digest", func(st *fakeStore) { st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event {
			return testFeedbackEvent("ws", "rpt-1", false)
		}, 0, 1},
		{"unsaved operator gets no completion", func(st *fakeStore) { st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event {
			e := taskApproval("ws")
			e.Category = CategoryCompletions
			return e
		}, 0, 0},
		{"saved digest overrides the role default", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeDigest), ScopeAll, nil)
		}, func() Event { return taskApproval("ws") }, 0, 1},
		{"saved off sends nothing", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeOff), ScopeAll, nil)
		}, func() Event { return taskApproval("ws") }, 0, 0},
		{"the actor is suppressed", func(st *fakeStore) { st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event {
			e := taskApproval("ws")
			e.ActorUserID = "op"
			return e
		}, 0, 0},
		{"the actor is suppressed on a task the actor subscribed to", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
		}, func() Event {
			e := taskApproval("ws")
			e.ActorUserID = "op"
			return e
		}, 0, 0},
		{"another actor does not suppress", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
		}, func() Event {
			e := taskApproval("ws")
			e.ActorUserID = "someone-else"
			return e
		}, 1, 0},
		{"subscribed drops a task the person did not subscribe to", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
			st.subscribe("ws", "t1", "other", store.TaskSubscriptionSubscribed)
		}, func() Event { return taskApproval("ws") }, 0, 0},
		{"subscribed keeps a task the person subscribed to", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
			st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
		}, func() Event { return taskApproval("ws") }, 1, 0},
		{"a workspace override to all beats the default scope", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, map[string]string{"ws": ScopeAll})
		}, func() Event { return taskApproval("ws") }, 1, 0},
		{"subscribed never filters a proposal", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
		}, func() Event {
			e, _ := DecisionProposalEvent("ws", core.Decision{ID: "DEC-9", Status: core.DecisionProposed}, "")
			return e
		}, 1, 0},
		{"subscribed never filters feedback", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeSubscribed, nil)
		}, func() Event { return testFeedbackEvent("ws", "rpt-2", true) }, 1, 0},
		{"a deactivated account is not routed", func(st *fakeStore) {
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.inactive["op"] = true
		}, func() Event { return taskApproval("ws") }, 0, 0},
		{"a member of another workspace is not routed", func(st *fakeStore) { st.member("other", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event { return taskApproval("ws") }, 0, 0},
		{"an unknown category routes nothing", func(st *fakeStore) { st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator) }, func() Event {
			e := taskApproval("ws")
			e.Category = "unknown"
			return e
		}, 0, 0},
	}
	for _, c := range cases {
		st, q := newFakeStore(), &fakeQueue{}
		c.setup(st)
		service, _ := newTestService(st, q)
		service.Notify(t.Context(), c.event())
		if got := len(q.ofKind("email_send")); got != c.immediate {
			t.Errorf("%s: immediate emails = %d, want %d", c.label, got, c.immediate)
		}
		if got := len(st.entries); got != c.digest {
			t.Errorf("%s: digest entries = %d, want %d", c.label, got, c.digest)
		}
		if got := len(q.ofKind("notification_digest")); got != c.digest {
			t.Errorf("%s: digest jobs = %d, want %d", c.label, got, c.digest)
		}
	}
}

func TestNotifyDisabledOrNilMakesNoStoreCall(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	service, _ := newTestService(st, q)
	service.MailEnabled = false
	service.Notify(t.Context(), taskApproval("ws"))
	ctx, done := service.WatchTasks(t.Context(), "t1")
	done(nil)
	if err := service.FlushDigest(ctx, "ws", queue.NotificationDigestArgs{WorkspaceID: "ws", UserID: "op", WindowKey: "w"}); err != nil {
		t.Fatalf("disabled flush returned an error")
	}
	var nilService *Router
	nilService.Notify(t.Context(), taskApproval("ws"))
	_, nilDone := nilService.WatchTasks(t.Context(), "t1")
	nilDone(nil)
	if err := nilService.FlushDigest(t.Context(), "ws", queue.NotificationDigestArgs{}); err != nil {
		t.Fatalf("nil flush returned an error")
	}
	if st.count() != 0 || len(q.jobs) != 0 {
		t.Fatalf("disabled mail made %d store calls and %d enqueues, want 0 and 0", st.count(), len(q.jobs))
	}
}

func TestNotifyImmediateEmailJob(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	service, _ := newTestService(st, q)
	st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
	event := taskApproval("ws")
	service.Notify(t.Context(), event)
	service.Notify(t.Context(), event)
	jobs := q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("immediate jobs while active = %d, want 1", len(jobs))
	}
	args := jobs[0].args.(queue.EmailSendArgs)
	wantKey := "notif:ws:" + event.Key + ":op"
	if jobs[0].key != wantKey || args.IdempotencyKey != wantKey {
		t.Fatalf("immediate key does not follow notif:<workspace>:<event_key>:<user_id>")
	}
	if args.RecipientUserID != "op" || !slices.Equal(args.RecipientWorkspaceIDs, []string{"ws"}) || jobs[0].maxAttempts != queue.EmailSendMaxAttempts || !jobs[0].scheduledAt.IsZero() {
		t.Fatalf("immediate job does not name its person, workspace, and attempt limit")
	}
	if !strings.Contains(args.Text, "https://conveyor.example.test/w/ws/tasks/t1") || !strings.Contains(args.Text, "Name of ws") || !strings.Contains(args.Text, "/w/ws/settings") {
		t.Fatalf("immediate text holds no workspace name, subject link, or Settings link")
	}
	// After the job finished, a hook that runs again enqueues the same key
	// again; the provider key drops the duplicate (invariant 8).
	q.complete()
	service.Notify(t.Context(), event)
	if again := q.ofKind("email_send"); len(again) != 2 || again[1].key != wantKey {
		t.Fatalf("a replay after completion did not enqueue the same key once more")
	}
}

func TestNotifyDigestEntryAndDeadlineJob(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.prefs["op"] = savedPrefs(allModes(ModeDigest), ScopeAll, nil)
	service, _ := newTestService(st, q)
	event := taskApproval("ws")
	service.Notify(t.Context(), event)
	service.Notify(t.Context(), event)
	if len(st.entries) != 1 {
		t.Fatalf("digest entries = %d, want 1 for one occurrence", len(st.entries))
	}
	jobs := q.ofKind("notification_digest")
	if len(jobs) != 1 {
		t.Fatalf("digest jobs = %d, want 1: a duplicate entry schedules nothing", len(jobs))
	}
	entry := st.entries[0]
	wantDeadline := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	if !entry.DeliverAfter.Equal(wantDeadline) || !jobs[0].scheduledAt.Equal(wantDeadline) {
		t.Fatalf("hourly digest deadline is not the next UTC hour")
	}
	args := jobs[0].args.(queue.NotificationDigestArgs)
	if args.UserID != "op" || args.WorkspaceID != "ws" || jobs[0].key != args.UniqueKey() || !strings.HasPrefix(args.WindowKey, "hourly@") || !args.DeliverAfter.Equal(wantDeadline) {
		t.Fatalf("digest job does not carry the person, workspace, window, and deadline")
	}
	if entry.SourceEventKey != "ws:"+event.Key || entry.TargetPath != event.TargetPath || entry.Category != CategoryApprovals {
		t.Fatalf("digest entry does not keep the occurrence key, target, and category")
	}
}

func TestNotifyFailuresAreLoggedAndIsolated(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{err: errors.New("queue down")}
	st.member("ws", "a", "a@example.test", core.WorkspaceRoleOperator)
	st.member("ws", "b", "b@example.test", core.WorkspaceRoleOperator)
	// Both people subscribed to the task, so each one receives its
	// approval under the unsaved subscribed scope.
	st.subscribe("ws", "t1", "a", store.TaskSubscriptionSubscribed)
	st.subscribe("ws", "t1", "b", store.TaskSubscriptionSubscribed)
	service, logs := newTestService(st, q)
	service.Notify(t.Context(), taskApproval("ws"))
	if len(*logs) != 2 {
		t.Fatalf("log lines = %d, want one per failed recipient", len(*logs))
	}
	st.insertErr = errors.New("insert failed")
	st.prefs["a"] = savedPrefs(allModes(ModeDigest), ScopeAll, nil)
	q.err = nil
	service.Notify(t.Context(), taskApproval("ws"))
	if len(q.ofKind("email_send")) != 1 {
		t.Fatalf("a digest write failure for one person stopped another person's email")
	}
}

func TestCheckRecipientTable(t *testing.T) {
	st := newFakeStore()
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.member("ws2", "op", "op@example.test", core.WorkspaceRoleViewer)
	st.member("ws", "gone", "gone@example.test", core.WorkspaceRoleOperator)
	st.inactive["gone"] = true
	service, _ := newTestService(st, &fakeQueue{})
	cases := []struct {
		label      string
		user       string
		workspaces []string
		want       bool
	}{
		{"active member", "op", []string{"ws"}, true},
		{"every named workspace viewable", "op", []string{"ws", "ws2"}, true},
		{"one workspace removed", "op", []string{"ws", "ws3"}, false},
		{"deactivated account", "gone", []string{"ws"}, false},
		{"no person", "", []string{"ws"}, false},
		{"no workspace and active", "op", nil, true},
		{"no workspace and deactivated", "gone", nil, false},
	}
	for _, c := range cases {
		got, err := service.CheckRecipient(t.Context(), c.user, c.workspaces)
		if err != nil || got != c.want {
			t.Errorf("%s: allowed=%v err=%v, want %v", c.label, got, err != nil, c.want)
		}
	}
	st.identityErr = errors.New("read failed")
	if _, err := service.CheckRecipient(t.Context(), "op", []string{"ws"}); err == nil {
		t.Fatalf("a failed read did not return an error")
	}
}

func TestPersonActorTable(t *testing.T) {
	cases := []struct {
		id   string
		role core.ActorRole
		want string
	}{
		{"user:usr_1", core.ActorHuman, "usr_1"},
		{" user:usr_1 ", core.ActorHuman, "usr_1"},
		{"usr_1", core.ActorHuman, ""},
		{"user:", core.ActorHuman, ""},
		{"user:a:b", core.ActorHuman, ""},
		{"agent:cred_1", core.ActorAgent, ""},
		{"user:usr_1", core.ActorAgent, ""},
		{"system:notifications", core.ActorSystem, ""},
		{"user:usr_1", core.ActorSystem, ""},
		{"worker:w1", core.ActorRunner, ""},
		{"", core.ActorHuman, ""},
	}
	for _, c := range cases {
		if got := PersonActor(c.id, c.role); got != c.want {
			t.Errorf("PersonActor(%q, %q) = %q, want %q", c.id, c.role, got, c.want)
		}
	}
}

// Notify reads an event's station once, for the first immediate email, and
// reuses it for every later recipient. A recipient who is suppressed, off,
// or on a digest, and a router with mail disabled, read no station. A failed
// station read sends every email without a belt and logs one line without the
// title (task body items 3 and 4; invariants 10, 11, and 15).
func TestNotifyStationReads(t *testing.T) {
	cases := []struct {
		label      string
		modes      map[string]string // user -> mode
		actor      string
		disabled   bool
		stationErr error
		wantEmails int
		wantReads  int
		wantBelt   bool
	}{
		{"two immediate recipients read once", map[string]string{"a": ModeImmediate, "b": ModeImmediate}, "", false, nil, 2, 1, true},
		{"an immediate and a digest recipient read once", map[string]string{"a": ModeDigest, "b": ModeImmediate}, "", false, nil, 1, 1, true},
		{"digest recipients read nothing", map[string]string{"a": ModeDigest, "b": ModeDigest}, "", false, nil, 0, 0, false},
		{"recipients whose mode is off read nothing", map[string]string{"a": ModeOff, "b": ModeOff}, "", false, nil, 0, 0, false},
		{"a suppressed actor and an off recipient read nothing", map[string]string{"a": ModeImmediate, "b": ModeOff}, "a", false, nil, 0, 0, false},
		{"disabled mail reads nothing", map[string]string{"a": ModeImmediate, "b": ModeImmediate}, "", true, nil, 0, 0, false},
		{"a failed station read sends every email without a belt", map[string]string{"a": ModeImmediate, "b": ModeImmediate}, "", false, errors.New("marker read failed"), 2, 1, false},
	}
	for _, c := range cases {
		st, q := newFakeStore(), &fakeQueue{}
		for _, user := range []string{"a", "b"} {
			st.member("ws", user, user+"@example.test", core.WorkspaceRoleOperator)
			st.prefs[user] = savedPrefs(allModes(c.modes[user]), ScopeAll, nil)
		}
		service, _ := newTestService(st, q)
		service.MailEnabled = !c.disabled
		var logs []string
		service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		reads := 0
		event := taskApproval("ws")
		event.Title = "Secret task title"
		event.ActorUserID = c.actor
		event.station = func(context.Context) (string, error) {
			reads++
			return StationImplement, c.stationErr
		}
		service.Notify(t.Context(), event)
		jobs := q.ofKind("email_send")
		if len(jobs) != c.wantEmails || reads != c.wantReads {
			t.Errorf("%s: emails = %d after %d station reads, want %d after %d", c.label, len(jobs), reads, c.wantEmails, c.wantReads)
			continue
		}
		for _, job := range jobs {
			html := job.args.(queue.EmailSendArgs).HTML
			if strings.Contains(html, currentLabel(CategoryApprovals, StationImplement)) != c.wantBelt {
				t.Errorf("%s: an email belt does not match the station read", c.label)
			}
		}
		if c.stationErr != nil && (len(logs) != 1 || strings.Contains(logs[0], "Secret task title")) {
			t.Errorf("%s: log lines = %d, want one line without the title", c.label, len(logs))
		}
	}
}

// categoryEvent returns an event of category: a task event on t1 for a task
// category, a decision or feedback event for a workspace category, and a
// real Forum comment event for forum that mentions op, with op in its
// audience, which reads no task subscription.
func categoryEvent(workspace, category string) Event {
	switch category {
	case CategoryProposals:
		e, _ := DecisionProposalEvent(workspace, core.Decision{ID: "DEC-9", Status: core.DecisionProposed}, "")
		return e
	case CategoryFeedback:
		return testFeedbackEvent(workspace, "rpt-1", false)
	case CategoryForum:
		e, _ := forumPostEvent(ForumPost{Kind: store.ForumPostComment, WorkspaceID: workspace, ThreadID: "fth-1", CommentID: "fcm-1", ThreadTitle: "Release plan",
			Actor: core.Actor{ID: store.UserActorID("author"), Role: core.ActorUser}, Author: store.ForumAuthor{ActorType: store.ForumActorUser, UserID: "author", DisplayName: "Ada"},
			MentionedUserIDs: []string{"op"}})
		// The comment mentions op, so op is in the audience AfterForumPost
		// builds (invariant 19). A Forum event without one is refused.
		e.audience = map[string]bool{"op": true}
		return e
	}
	e := taskApproval(workspace)
	e.Category = category
	e.Key = TaskEventKey("t1", category, "event-7")
	return e
}

// The task subscription filter (req-operator-notifications AC-3.2, AC-5.1;
// component-operator-notifications invariant 6; DEC-163(5)). For every
// effective scope, every explicit state of the recipient's row, every
// category, and both delivery modes, a task category is delivered only as
// the scope and the row allow, and a workspace category is delivered
// whatever the row says. The table gives eligibility through this filter
// only.
func TestNotifySubscriptionFilterTable(t *testing.T) {
	rows := []struct {
		scope, state string
		task         bool
	}{
		{ScopeAll, store.TaskSubscriptionSubscribed, true},
		{ScopeAll, store.TaskSubscriptionUnsubscribed, false},
		{ScopeAll, "", true},
		{ScopeSubscribed, store.TaskSubscriptionSubscribed, true},
		{ScopeSubscribed, store.TaskSubscriptionUnsubscribed, false},
		{ScopeSubscribed, "", false},
	}
	for _, row := range rows {
		for _, category := range Categories {
			for _, mode := range []string{ModeImmediate, ModeDigest} {
				st, q := newFakeStore(), &fakeQueue{}
				st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
				st.prefs["op"] = savedPrefs(allModes(mode), row.scope, nil)
				if row.state != "" {
					st.subscribe("ws", "t1", "op", row.state)
				}
				service, _ := newTestService(st, q)
				service.Notify(t.Context(), categoryEvent("ws", category))
				want := row.task || !taskScoped(category)
				got := len(q.ofKind("email_send")) + len(st.entries)
				if (got == 1) != want || got > 1 {
					t.Errorf("scope %s, row %q, %s, %s: deliveries = %d, want delivered=%v", row.scope, row.state, category, mode, got, want)
				}
				wantReads := 0
				if taskScoped(category) {
					wantReads = 1
				}
				if st.subListCalls != wantReads {
					t.Errorf("scope %s, %s: subscription reads = %d, want %d", row.scope, category, st.subListCalls, wantReads)
				}
			}
		}
	}
}

// The effective scope comes from a workspace override, then the saved
// default, then the unsaved default subscribed (req-operator-notifications
// AC-1.2, AC-3.2).
func TestNotifySubscriptionScopeSources(t *testing.T) {
	cases := []struct {
		label  string
		prefs  store.NotificationPreferences
		state  string
		wanted bool
	}{
		{"unsaved, no row", store.NotificationPreferences{}, "", false},
		{"unsaved, subscribed", store.NotificationPreferences{}, store.TaskSubscriptionSubscribed, true},
		{"saved all, no row", savedPrefs(allModes(ModeImmediate), ScopeAll, nil), "", true},
		{"saved all, unsubscribed", savedPrefs(allModes(ModeImmediate), ScopeAll, nil), store.TaskSubscriptionUnsubscribed, false},
		{"saved subscribed, override all, no row", savedPrefs(allModes(ModeImmediate), ScopeSubscribed, map[string]string{"ws": ScopeAll}), "", true},
		{"saved all, override subscribed, no row", savedPrefs(allModes(ModeImmediate), ScopeAll, map[string]string{"ws": ScopeSubscribed}), "", false},
		{"saved all, override subscribed, subscribed", savedPrefs(allModes(ModeImmediate), ScopeAll, map[string]string{"ws": ScopeSubscribed}), store.TaskSubscriptionSubscribed, true},
		{"override for another workspace does not apply", savedPrefs(allModes(ModeImmediate), ScopeSubscribed, map[string]string{"other": ScopeAll}), "", false},
	}
	for _, c := range cases {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
		if c.prefs.Version != 0 {
			st.prefs["op"] = c.prefs
		}
		if c.state != "" {
			st.subscribe("ws", "t1", "op", c.state)
		}
		service, _ := newTestService(st, q)
		service.Notify(t.Context(), taskApproval("ws"))
		if got := len(q.ofKind("email_send")) == 1; got != c.wanted {
			t.Errorf("%s: delivered = %v, want %v", c.label, got, c.wanted)
		}
	}
}

// A task event reads its task's subscriptions once, whatever the number of
// recipients, and uses only the rows of that task in that workspace.
func TestNotifyReadsTaskSubscriptionsOncePerEvent(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	for _, user := range []string{"a", "b", "c", "d"} {
		st.member("ws", user, user+"@example.test", core.WorkspaceRoleOperator)
	}
	st.subscribe("ws", "t1", "a", store.TaskSubscriptionSubscribed)
	// Rows of another task and of another workspace never count.
	st.subscribe("ws", "t2", "b", store.TaskSubscriptionSubscribed)
	st.subscribe("ws2", "t1", "c", store.TaskSubscriptionSubscribed)
	service, _ := newTestService(st, q)
	service.Notify(t.Context(), taskApproval("ws"))
	if st.subListCalls != 1 {
		t.Fatalf("subscription reads = %d for four recipients, want 1", st.subListCalls)
	}
	jobs := q.ofKind("email_send")
	if len(jobs) != 1 || !strings.HasSuffix(jobs[0].key, ":a") {
		t.Fatalf("emails = %d, want one to the person subscribed to this task in this workspace", len(jobs))
	}
	// A workspace with no recipients reads no subscription.
	empty, q2 := newFakeStore(), &fakeQueue{}
	service, _ = newTestService(empty, q2)
	service.Notify(t.Context(), taskApproval("ws"))
	if empty.subListCalls != 0 {
		t.Fatalf("an event with no recipients read the task's subscriptions")
	}
}

// A failed subscription read abandons the event: it is logged with no
// address, nobody is notified, and nothing reaches the caller
// (component-operator-notifications invariant 11). A workspace category
// event does not read subscriptions, so the same failure does not stop it.
func TestNotifySubscriptionReadFailureSkipsTheEvent(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
	st.prefs["op"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	st.subListErr = errors.New("subscription read failed")
	service, logs := newTestService(st, q)
	service.Notify(t.Context(), taskApproval("ws"))
	if len(q.jobs) != 0 || len(st.entries) != 0 {
		t.Fatalf("an event whose subscription read failed notified someone")
	}
	if len(*logs) != 1 || !strings.Contains((*logs)[0], "task subscription read failed") || strings.Contains((*logs)[0], "op@example.test") {
		t.Fatalf("the failed subscription read was not logged once without an address")
	}
	service.Notify(t.Context(), testFeedbackEvent("ws", "rpt-3", false))
	if len(q.ofKind("email_send")) != 1 {
		t.Fatalf("a failed subscription read stopped a workspace category event")
	}
}

// TestNotifyRefusesForumEventWithoutAudience proves that a Forum event with
// no audience fails closed before any store read, whatever its entry and
// whatever the recipient's mode and task scope: no recipient or preference
// read, no email job, and no digest entry (component-operator-notifications
// v5 invariant 19; req-operator-notifications AC-3.2, AC-6.2). The member
// below is neither mentioned nor subscribed, and holds forum in every mode.
func TestNotifyRefusesForumEventWithoutAudience(t *testing.T) {
	post := ForumPost{Kind: store.ForumPostComment, WorkspaceID: "ws", ThreadID: "fth-1", CommentID: "fcm-1", ThreadTitle: "Release plan",
		Actor: core.Actor{ID: store.UserActorID("author"), Role: core.ActorUser}, Author: store.ForumAuthor{ActorType: store.ForumActorUser, UserID: "author", DisplayName: "Ada"}}
	for _, audience := range []map[string]bool{nil, {}} {
		for _, mode := range []string{ModeImmediate, ModeDigest} {
			for _, scope := range []string{ScopeAll, ScopeSubscribed} {
				for _, entry := range []string{"Notify", "deliver"} {
					label := fmt.Sprintf("audience %d, %s, scope %s, %s", len(audience), mode, scope, entry)
					st, q := newFakeStore(), &fakeQueue{}
					st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
					st.prefs["op"] = savedPrefs(allModes(mode), scope, nil)
					service, logs := newTestService(st, q)
					e, ok := forumPostEvent(post)
					if !ok {
						t.Fatalf("%s: the Forum event did not build", label)
					}
					e.audience = audience
					if entry == "Notify" {
						service.Notify(t.Context(), e)
					} else {
						service.deliver(t.Context(), e)
					}
					if st.count() != 0 || st.forumListCalls != 0 || st.subListCalls != 0 {
						t.Errorf("%s: store reads = %d, want 0", label, st.count())
					}
					if len(q.jobs) != 0 || len(st.entries) != 0 {
						t.Errorf("%s: jobs = %d, digest entries = %d, want none", label, len(q.jobs), len(st.entries))
					}
					if len(*logs) != 1 {
						t.Errorf("%s: log lines = %d, want 1", label, len(*logs))
					}
				}
			}
		}
	}
}

// testWatcherReport is a stored, open watcher's report of environment env-1.
func testWatcherReport(id, kind, summary, service string, count int64) store.FeedbackReport {
	return store.FeedbackReport{ID: id, EnvironmentID: "env-1", Kind: kind, Key: id, Summary: summary, Service: service, Count: count,
		State: store.FeedbackReportOpen, InInbox: true, Origin: store.FeedbackReportOrigin{Source: store.FeedbackSourceReport, Label: "key-1"}}
}

// testReplyReport is a stored, open reply message of reply link rl-1.
func testReplyReport(id, messageType, summary string) store.FeedbackReport {
	return store.FeedbackReport{ID: id, Kind: store.FeedbackReportMessage, MessageType: messageType, Key: id, Summary: summary, Count: 1,
		State: store.FeedbackReportOpen, InInbox: true, Origin: store.FeedbackReportOrigin{Source: store.FeedbackSourceReplyLink, Label: "rl-1"}}
}

// testFeedbackEvent is the feedback event of a report that was read: a
// watcher's alert in "Runtime production", or a reply message of crate
// "Replies".
func testFeedbackEvent(workspace, reportID string, reply bool) Event {
	report, name := testWatcherReport(reportID, store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 2), "Runtime production"
	if reply {
		report, name = testReplyReport(reportID, store.ReplyMessageProblem, "The export button does nothing."), "Replies"
	}
	e, failed := FeedbackReportEvent(workspace, report, name)
	if failed != "" {
		panic("the test feedback event fell back to the fixed copy")
	}
	return e
}

// batchReader is a FeedbackReportsReader over a fixed answer that counts its
// calls.
type batchReader struct {
	mu      sync.Mutex
	calls   int
	reports []store.FeedbackReport
	details store.FeedbackReportDetails
	err     error
}

func (r *batchReader) ReadFeedbackReports(context.Context, []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return r.reports, r.details, r.err
}

// crateReader is a CrateNameReader over fixed names that counts its calls.
type crateReader struct {
	calls int
	names map[string]string
	err   error
}

func (r *crateReader) CrateNames(context.Context, []string) (map[string]string, error) {
	r.calls++
	return r.names, r.err
}

// TestNotifyFeedbackReportsReadsOnceAndRendersOnce proves that the report
// hook reads its reports once for every report and recipient, that every
// immediate recipient gets the same rendered email with the count of that
// read, and that disabled mail reads nothing (component-operator-
// notifications v6 invariants 11 and 20).
func TestNotifyFeedbackReportsReadsOnceAndRendersOnce(t *testing.T) {
	st, q := newFakeStore(), &fakeQueue{}
	for _, user := range []string{"op1", "op2", "op3"} {
		st.member("ws", user, user+"@example.test", core.WorkspaceRoleOperator)
	}
	st.prefs["op1"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	st.prefs["op2"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
	service, _ := newTestService(st, q)
	reader := &batchReader{
		reports: []store.FeedbackReport{
			testWatcherReport("rpt-1", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1),
			testWatcherReport("rpt-2", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 3),
		},
		details: store.FeedbackReportDetails{Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: "Runtime production"}}},
	}
	service.NotifyFeedbackReports(t.Context(), reader, "ws", "env-1", []string{"rpt-1", "rpt-2"})
	if reader.calls != 1 {
		t.Fatalf("report reads = %d, want 1", reader.calls)
	}
	emails := q.ofKind("email_send")
	if len(emails) != 4 || len(st.entries) != 2 {
		t.Fatalf("emails = %d, digest entries = %d, want 4 and 2", len(emails), len(st.entries))
	}
	byReport := map[string][]queue.EmailSendArgs{}
	for _, job := range emails {
		args := job.args.(queue.EmailSendArgs)
		report := "rpt-1"
		if strings.Contains(job.key, "rpt-2") {
			report = "rpt-2"
		}
		byReport[report] = append(byReport[report], args)
	}
	lines := map[string]string{"rpt-1": "Alert in Runtime production, service auth-api. Seen 1 time.", "rpt-2": "Alert in Runtime production, service edge. Seen 3 times."}
	for report, list := range byReport {
		if len(list) != 2 || list[0].Subject != list[1].Subject || list[0].Text != list[1].Text || list[0].HTML != list[1].HTML || list[0].To == list[1].To {
			t.Fatalf("%s: the recipients did not get one rendered email each", report)
		}
		if !strings.Contains(list[0].Text, "\n"+lines[report]+"\n") || !strings.HasPrefix(list[0].Subject, "New alert in Runtime production: A pre-stop hook failed on a pod of ") {
			t.Fatalf("%s: the email does not name the report", report)
		}
	}
	for _, entry := range st.entries {
		if entry.Summary != lines[entry.SubjectID] {
			t.Fatalf("digest entry of %s reads %q", entry.SubjectID, entry.Summary)
		}
	}

	disabled := &batchReader{}
	service.MailEnabled = false
	service.NotifyFeedbackReports(t.Context(), disabled, "ws", "env-1", []string{"rpt-1"})
	service.NotifyReplyMessage(t.Context(), &crateReader{}, "ws", testReplyReport("rpt-9", store.ReplyMessageProblem, "S"), "cr-1")
	if disabled.calls != 0 {
		t.Fatalf("disabled mail read the reports")
	}
	var nilRouter *Router
	nilRouter.NotifyFeedbackReports(t.Context(), disabled, "ws", "env-1", []string{"rpt-1"})
	if disabled.calls != 0 {
		t.Fatalf("a nil router read the reports")
	}
}

// TestNotifyFeedbackHookFailures proves the fixed copy and the single log
// line of each hook failure, with no report text, name, or error in the line
// (invariant 20), and that delivery continues.
func TestNotifyFeedbackHookFailures(t *testing.T) {
	watcher := testWatcherReport("rpt-1", store.FeedbackReportError, "Request failed for checkout", "", 1)
	environments := store.FeedbackReportDetails{Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: "Prod"}}}
	cases := []struct {
		label     string
		run       func(*Router)
		wantTitle string
		wantLog   string
	}{
		{"no report reader", func(s *Router) { s.NotifyFeedbackReports(t.Context(), nil, "ws", "env-1", []string{"rpt-1"}) },
			"New feedback report", "field=report report_id=rpt-1"},
		{"the batch read fails", func(s *Router) {
			s.NotifyFeedbackReports(t.Context(), &batchReader{err: errors.New("read failed: Request failed for checkout")}, "ws", "env-1", []string{"rpt-1"})
		}, "New feedback report", "field=report report_id=rpt-1"},
		{"the read leaves the report out", func(s *Router) {
			s.NotifyFeedbackReports(t.Context(), &batchReader{details: environments}, "ws", "env-1", []string{"rpt-1"})
		}, "New feedback report", "field=report report_id=rpt-1"},
		{"the environment has no name", func(s *Router) {
			s.NotifyFeedbackReports(t.Context(), &batchReader{reports: []store.FeedbackReport{watcher}}, "ws", "env-1", []string{"rpt-1"})
		}, "New feedback report", "field=environment_name report_id=rpt-1"},
		{"no crate reader", func(s *Router) {
			s.NotifyReplyMessage(t.Context(), nil, "ws", testReplyReport("rpt-1", store.ReplyMessageProblem, "Request failed for checkout"), "cr-1")
		}, "New message", "field=crate_name report_id=rpt-1"},
		{"the crate read fails", func(s *Router) {
			s.NotifyReplyMessage(t.Context(), &crateReader{err: errors.New("crate read failed: Request failed for checkout")}, "ws", testReplyReport("rpt-1", store.ReplyMessageProblem, "Request failed for checkout"), "cr-1")
		}, "New message", "field=crate_name report_id=rpt-1"},
		{"the crate read has no name", func(s *Router) {
			s.NotifyReplyMessage(t.Context(), &crateReader{names: map[string]string{"cr-1": " "}}, "ws", testReplyReport("rpt-1", store.ReplyMessageProblem, "Request failed for checkout"), "cr-1")
		}, "New message", "field=crate_name report_id=rpt-1"},
		{"the stored report is no reply message", func(s *Router) {
			s.NotifyReplyMessage(t.Context(), &crateReader{names: map[string]string{"cr-1": "Replies"}}, "ws", watcher, "cr-1")
		}, "New message", "field=report report_id=rpt-1"},
	}
	for _, c := range cases {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
		service, _ := newTestService(st, q)
		var logs []string
		service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		c.run(service)
		if len(st.entries) != 1 || st.entries[0].Title != c.wantTitle {
			t.Fatalf("%s: entries = %d, want one with the fixed title %q", c.label, len(st.entries), c.wantTitle)
		}
		if len(logs) != 1 || !strings.HasPrefix(logs[0], "Feedback email uses fixed text. workspace=ws environment_id=") || !strings.Contains(logs[0], " outcome=read_failed ") {
			t.Fatalf("%s: logs = %q, want one fixed-text line", c.label, logs)
		}
		field, report, _ := strings.Cut(c.wantLog, " ")
		if !strings.HasSuffix(logs[0], field) || !strings.Contains(logs[0], " "+report+" ") {
			t.Fatalf("%s: log line %q does not name %s", c.label, logs[0], c.wantLog)
		}
		if strings.Contains(logs[0], "Request failed") || strings.Contains(logs[0], "checkout") || strings.Contains(logs[0], "Prod") {
			t.Fatalf("%s: the log line holds report text, a name, or an error", c.label)
		}
	}
}

// TestFeedbackWriteFailuresLogNoErrorText proves that a failed feedback
// digest write or email enqueue logs no error text, which could hold report
// text, while every other category logs its error as before (invariant 20).
func TestFeedbackWriteFailuresLogNoErrorText(t *testing.T) {
	for _, mode := range []string{ModeImmediate, ModeDigest} {
		for _, feedback := range []bool{true, false} {
			st, q := newFakeStore(), &fakeQueue{err: errors.New("queue full: Request failed for checkout")}
			st.member("ws", "op", "op@example.test", core.WorkspaceRoleOperator)
			st.prefs["op"] = savedPrefs(allModes(mode), ScopeAll, nil)
			st.subscribe("ws", "t1", "op", store.TaskSubscriptionSubscribed)
			service, _ := newTestService(st, q)
			var logs []string
			service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			event := taskApproval("ws")
			if feedback {
				event = testFeedbackEvent("ws", "rpt-1", false)
			}
			service.Notify(t.Context(), event)
			if len(logs) != 1 {
				t.Fatalf("%s feedback=%v: logs = %q, want one line", mode, feedback, logs)
			}
			if leaked := strings.Contains(logs[0], "error="); leaked == feedback {
				t.Fatalf("%s feedback=%v: log line %q", mode, feedback, logs[0])
			}
		}
	}
}

func waitProbeContextDone(ctx context.Context, limit time.Duration) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("probe context has no deadline")
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("deadline probe timed out waiting for context expiry")
	}
}

type deadlineBatchReader struct {
	sawDeadline bool
	reports     []store.FeedbackReport
	details     store.FeedbackReportDetails
	block       bool
}

func (r *deadlineBatchReader) ReadFeedbackReports(ctx context.Context, _ []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	_, r.sawDeadline = ctx.Deadline()
	if r.block {
		return nil, store.FeedbackReportDetails{}, waitProbeContextDone(ctx, time.Second)
	}
	return r.reports, r.details, nil
}

type deadlineCrateReader struct {
	sawDeadline bool
	names       map[string]string
	block       bool
}

func (r *deadlineCrateReader) CrateNames(ctx context.Context, _ []string) (map[string]string, error) {
	_, r.sawDeadline = ctx.Deadline()
	if r.block {
		return nil, waitProbeContextDone(ctx, time.Second)
	}
	return r.names, nil
}

type deadlineStoreWrapper struct {
	*fakeStore
	mu             sync.Mutex
	recipientCalls int
	prefCalls      int
	workspaceCalls int
	insertCalls    int
	sawDeadlines   map[string]bool
	blockOn        string
	cancelAfter    context.CancelFunc
}

func newDeadlineStoreWrapper(inner *fakeStore, blockOn string, cancelAfter context.CancelFunc) *deadlineStoreWrapper {
	return &deadlineStoreWrapper{
		fakeStore:    inner,
		sawDeadlines: map[string]bool{},
		blockOn:      blockOn,
		cancelAfter:  cancelAfter,
	}
}

func (w *deadlineStoreWrapper) record(ctx context.Context, name string) error {
	_, hasDeadline := ctx.Deadline()
	w.mu.Lock()
	w.sawDeadlines[name] = hasDeadline
	switch name {
	case "recipients":
		w.recipientCalls++
	case "prefs":
		w.prefCalls++
	case "workspace":
		w.workspaceCalls++
	case "insert":
		w.insertCalls++
	}
	shouldBlock := w.blockOn == name
	cancel := w.cancelAfter
	w.mu.Unlock()
	if shouldBlock {
		if cancel != nil {
			cancel()
		}
		return waitProbeContextDone(ctx, time.Second)
	}
	return nil
}

func (w *deadlineStoreWrapper) ListNotificationRecipients(ctx context.Context, workspaceID string) ([]store.NotificationRecipient, error) {
	if err := w.record(ctx, "recipients"); err != nil {
		return nil, err
	}
	return w.fakeStore.ListNotificationRecipients(ctx, workspaceID)
}

func (w *deadlineStoreWrapper) GetNotificationPreferences(ctx context.Context, userID string) (store.NotificationPreferences, error) {
	if err := w.record(ctx, "prefs"); err != nil {
		return store.NotificationPreferences{}, err
	}
	return w.fakeStore.GetNotificationPreferences(ctx, userID)
}

func (w *deadlineStoreWrapper) GetWorkspace(ctx context.Context, workspaceID string) (core.Workspace, error) {
	if err := w.record(ctx, "workspace"); err != nil {
		return core.Workspace{}, err
	}
	return w.fakeStore.GetWorkspace(ctx, workspaceID)
}

func (w *deadlineStoreWrapper) InsertNotificationDigestEntry(ctx context.Context, entry store.NotificationDigestEntry) (bool, error) {
	if err := w.record(ctx, "insert"); err != nil {
		return false, err
	}
	return w.fakeStore.InsertNotificationDigestEntry(ctx, entry)
}

// TestNotifyFeedbackPreservesDeadline proves that NotifyFeedbackReports and
// NotifyReplyMessage preserve ctx's deadline through the initial hook read and
// every downstream store read, digest write, and enqueue call, stop starting
// remaining events and recipients on expiry, emit one plain-English IDs-only
// log line, and leave ordinary Notify cancellation detachment intact.
func TestNotifyFeedbackPreservesDeadline(t *testing.T) {
	t.Run("initial report batch read honors deadline and skips fallback", func(t *testing.T) {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "op1", "op1@example.test", core.WorkspaceRoleOperator)
		wrapped := newDeadlineStoreWrapper(st, "", nil)
		service, _ := newTestService(st, q)
		service.Store = wrapped
		service.Identities = wrapped
		var logs []string
		service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

		reader := &deadlineBatchReader{block: true}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		service.NotifyFeedbackReports(ctx, reader, "ws", "env-1", []string{"rpt-1", "rpt-2"})

		if !reader.sawDeadline {
			t.Fatal("ReadFeedbackReports did not receive a deadline context")
		}
		if wrapped.recipientCalls != 0 || len(q.jobs) != 0 || len(st.entries) != 0 {
			t.Fatalf("after expired batch read: recipients=%d jobs=%d entries=%d, want all 0", wrapped.recipientCalls, len(q.jobs), len(st.entries))
		}
		want := "Conveyor stopped feedback report notifications because the time limit passed. workspace=ws environment_id=env-1 report_id=rpt-1,rpt-2"
		if len(logs) != 1 || logs[0] != want {
			t.Fatalf("logs = %q, want [%q]", logs, want)
		}
	})

	t.Run("initial reply crate read honors deadline and skips fallback", func(t *testing.T) {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "op1", "op1@example.test", core.WorkspaceRoleOperator)
		wrapped := newDeadlineStoreWrapper(st, "", nil)
		service, _ := newTestService(st, q)
		service.Store = wrapped
		service.Identities = wrapped
		var logs []string
		service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

		reader := &deadlineCrateReader{block: true}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		service.NotifyReplyMessage(ctx, reader, "ws", testReplyReport("rpt-9", store.ReplyMessageProblem, "Secret message"), "cr-1")

		if !reader.sawDeadline {
			t.Fatal("CrateNames did not receive a deadline context")
		}
		if wrapped.recipientCalls != 0 || len(q.jobs) != 0 || len(st.entries) != 0 {
			t.Fatalf("after expired crate read: recipients=%d jobs=%d entries=%d, want all 0", wrapped.recipientCalls, len(q.jobs), len(st.entries))
		}
		want := "Conveyor stopped reply message notifications because the time limit passed. workspace=ws crate_id=cr-1 report_id=rpt-9"
		if len(logs) != 1 || logs[0] != want {
			t.Fatalf("logs = %q, want [%q]", logs, want)
		}
	})

	for _, stage := range []string{"recipients", "prefs", "workspace", "insert", "enqueue"} {
		t.Run("downstream expiry at "+stage+" stops remaining recipients and events", func(t *testing.T) {
			st, q := newFakeStore(), &fakeQueue{}
			st.member("ws", "op1", "op1@example.test", core.WorkspaceRoleOperator)
			st.member("ws", "op2", "op2@example.test", core.WorkspaceRoleOperator)
			if stage == "enqueue" {
				st.prefs["op1"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
				st.prefs["op2"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			wrapped := newDeadlineStoreWrapper(st, stage, cancel)
			service, _ := newTestService(st, q)
			service.Store = wrapped
			service.Identities = wrapped
			var enqueueCalls int
			var enqueueSawDeadline bool
			service.Enqueue = func(ectx context.Context, workspace, kind, key string, args any, maxAttempts int, now, scheduledAt time.Time) (bool, error) {
				enqueueCalls++
				_, enqueueSawDeadline = ectx.Deadline()
				if stage == "enqueue" {
					cancel()
					return false, waitProbeContextDone(ectx, time.Second)
				}
				return q.enqueue(ectx, workspace, kind, key, args, maxAttempts, now, scheduledAt)
			}
			var logs []string
			service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }

			reader := &deadlineBatchReader{
				reports: []store.FeedbackReport{
					testWatcherReport("rpt-1", store.FeedbackReportError, "Secret failure one", "api", 1),
					testWatcherReport("rpt-2", store.FeedbackReportError, "Secret failure two", "api", 1),
				},
				details: store.FeedbackReportDetails{Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: "Prod"}}},
			}
			service.NotifyFeedbackReports(ctx, reader, "ws", "env-1", []string{"rpt-1", "rpt-2"})

			if !reader.sawDeadline {
				t.Fatal("initial batch read did not see deadline")
			}
			if stage == "enqueue" {
				if !enqueueSawDeadline || enqueueCalls != 1 {
					t.Fatalf("enqueueSawDeadline=%v enqueueCalls=%d, want true and 1 (stopped before second recipient and second event)", enqueueSawDeadline, enqueueCalls)
				}
			} else if !wrapped.sawDeadlines[stage] {
				t.Fatalf("stage %s did not receive a deadline context", stage)
			}
			if wrapped.recipientCalls != 1 {
				t.Fatalf("recipientCalls=%d, want 1 (stopped before starting second event)", wrapped.recipientCalls)
			}
			if stage != "recipients" && wrapped.prefCalls != 1 {
				t.Fatalf("prefCalls=%d, want 1 (stopped before starting second recipient)", wrapped.prefCalls)
			}
			want := "Conveyor stopped feedback report notifications because the time limit passed. workspace=ws environment_id=env-1 report_id=rpt-1,rpt-2"
			if len(logs) != 1 || logs[0] != want {
				t.Fatalf("logs = %q, want [%q]", logs, want)
			}
		})
	}

	t.Run("ordinary Notify still detaches caller cancellation", func(t *testing.T) {
		st, q := newFakeStore(), &fakeQueue{}
		st.member("ws", "op1", "op1@example.test", core.WorkspaceRoleOperator)
		st.prefs["op1"] = savedPrefs(allModes(ModeImmediate), ScopeAll, nil)
		st.subscribe("ws", "t1", "op1", store.TaskSubscriptionSubscribed)
		service, _ := newTestService(st, q)

		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		service.Notify(cancelled, taskApproval("ws"))
		if got := len(q.ofKind("email_send")); got != 1 {
			t.Fatalf("ordinary Notify with cancelled ctx sent %d emails, want 1", got)
		}
	})
}
