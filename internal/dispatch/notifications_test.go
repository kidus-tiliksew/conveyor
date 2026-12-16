package dispatch

// Notification wiring in the dispatcher (component-operator-notifications
// invariants 7, 9, 10, 13, and 14; req-operator-notifications AC-2.1,
// AC-2.4, AC-3.3, AC-3.4). Failure messages print fixed labels, counts, and
// booleans, never an address or a key.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// notifyStore is a counting routing store: one operator, "op", in the
// workspace "test". With no prefs set, "op" keeps the unsaved defaults: the
// operator's role modes and the subscribed task scope. "op" holds a
// subscribed row on every task, as the person who took part in each one,
// unless states names the task: then "op" holds the row states gives, and an
// empty state is no row.
type notifyStore struct {
	mu      sync.Mutex
	calls   int
	removed bool
	readErr error
	entries []store.NotificationDigestEntry
	prefs   store.NotificationPreferences
	states  map[string]string
	// held, when set, reports whether a task side-effect lock is held, and
	// underLock counts the routing reads made while it is.
	held      *atomic.Bool
	underLock int
}

func (n *notifyStore) hit() {
	n.mu.Lock()
	n.calls++
	if n.held != nil && n.held.Load() {
		n.underLock++
	}
	n.mu.Unlock()
}

func (n *notifyStore) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	n.hit()
	return n.prefs, nil
}

// setState gives "op" the row state on one task; empty is no row.
func (n *notifyStore) setState(taskID, state string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.states == nil {
		n.states = map[string]string{}
	}
	n.states[taskID] = state
}

// Routing reads ListTaskSubscriptions; Get and Set fail if a test reaches
// them.
func (n *notifyStore) GetTaskSubscription(context.Context, string, string, string) (store.TaskSubscription, bool, error) {
	return store.TaskSubscription{}, false, errors.New("not used")
}
func (n *notifyStore) ListTaskSubscriptions(_ context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	n.hit()
	n.mu.Lock()
	defer n.mu.Unlock()
	state, named := n.states[taskID]
	if !named {
		state = store.TaskSubscriptionSubscribed
	}
	if state == "" {
		return nil, nil
	}
	return []store.TaskSubscription{{WorkspaceID: workspaceID, TaskID: taskID, UserID: "op", State: state}}, nil
}
func (n *notifyStore) SetTaskSubscription(context.Context, string, string, string, string, time.Time) (store.TaskSubscription, error) {
	return store.TaskSubscription{}, errors.New("not used")
}
func (n *notifyStore) EnsureTaskSubscription(_ context.Context, _, taskID, userID string, override bool, _ time.Time) error {
	if userID != "op" {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if state, named := n.states[taskID]; named && (state == "" || (state == store.TaskSubscriptionUnsubscribed && override)) {
		n.states[taskID] = store.TaskSubscriptionSubscribed
	}
	return nil
}
func (n *notifyStore) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, errors.New("not used")
}
func (n *notifyStore) InsertNotificationDigestEntry(_ context.Context, entry store.NotificationDigestEntry) (bool, error) {
	n.hit()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.entries = append(n.entries, entry)
	return true, nil
}
func (n *notifyStore) ListDueNotificationDigestEntries(_ context.Context, userID string, now time.Time) ([]store.NotificationDigestEntry, error) {
	n.hit()
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []store.NotificationDigestEntry
	for _, entry := range n.entries {
		if entry.DeliveredAt == nil && !entry.DeliverAfter.After(now) {
			out = append(out, entry)
		}
	}
	return out, nil
}
func (n *notifyStore) MarkNotificationDigestEntriesDelivered(_ context.Context, _ string, ids []string, at time.Time) ([]string, error) {
	n.hit()
	n.mu.Lock()
	defer n.mu.Unlock()
	var marked []string
	for i := range n.entries {
		for _, id := range ids {
			if n.entries[i].ID == id && n.entries[i].DeliveredAt == nil {
				n.entries[i].DeliveredAt = &at
				marked = append(marked, id)
			}
		}
	}
	return marked, nil
}
func (n *notifyStore) ListNotificationRecipients(_ context.Context, workspaceID string) ([]store.NotificationRecipient, error) {
	n.hit()
	if workspaceID != "test" {
		return nil, nil
	}
	return []store.NotificationRecipient{{UserID: "op", Email: "op@example.test", Role: core.WorkspaceRoleOperator}}, nil
}
func (n *notifyStore) GetCallerIdentity(_ context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	n.hit()
	if n.readErr != nil {
		return core.CallerIdentity{}, n.readErr
	}
	if userID != "op" || (workspaceID != "" && (workspaceID != "test" || n.removed)) {
		return core.CallerIdentity{}, store.ErrNotFound
	}
	return core.CallerIdentity{ID: "op", Email: "op@example.test", Role: core.WorkspaceRoleOperator}, nil
}
func (n *notifyStore) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	n.hit()
	return core.Workspace{ID: id, Name: "Test"}, nil
}

type recordedJob struct {
	workspace, kind, key string
	args                 any
	scheduledAt          time.Time
}

type jobRecorder struct {
	mu   sync.Mutex
	jobs []recordedJob
}

func (r *jobRecorder) enqueue(_ context.Context, workspace, kind, key string, args any, _ int, _, scheduledAt time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, recordedJob{workspace: workspace, kind: kind, key: key, args: args, scheduledAt: scheduledAt})
	return true, nil
}

func (r *jobRecorder) forTask(taskID string) []recordedJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recordedJob
	for _, job := range r.jobs {
		if strings.Contains(job.key, ":task:"+taskID+":") {
			out = append(out, job)
		}
	}
	return out
}

func notificationService(st store.Store, routing *notifyStore, jobs *jobRecorder) *notifications.Router {
	now := func() time.Time { return time.Now().UTC() }
	return &notifications.Router{
		Store: routing, Identities: routing, MailEnabled: true, PublicURL: "https://conveyor.example.test",
		Enqueue: jobs.enqueue, Tasks: notifications.StoreTaskStates(st, nil), Now: now,
		Logf: func(string, ...any) {},
	}
}

// routingSubscriptions is the automatic subscription recorder on the
// routing store.
func routingSubscriptions(routing *notifyStore) notifications.Subscriptions {
	return notifications.Subscriptions{Store: routing, Logf: func(string, ...any) {}}
}

// state reads "op"'s row state on one task, and whether the test named it.
func (n *notifyStore) state(taskID string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	state, named := n.states[taskID]
	return state, named
}

// installWatch installs the plane hook for one test. The test runs alone, as
// no test here calls t.Parallel.
func installWatch(t *testing.T, service *notifications.Router) {
	t.Helper()
	taskops.InstallWatch(service.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
}

// approvedWithFailedCheck drives an approving verdict whose check status read
// finds a failed check, so the task enters check_hold with the merge gate off
// (req-review-gates-evidence AC-1.6).
func approvedWithFailedCheck(t *testing.T, d *Dispatcher, st store.Store, ctx context.Context, id string) {
	t.Helper()
	task := core.Task{ID: id, Workspace: "test", Repo: "app", Title: "Hold title", Branch: "conveyor/" + id, BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal("create task failed")
	}
	job := core.Job{ID: id + "-review-1-seat-1", TaskID: id, Stage: core.StageReview, State: core.JobDone, ModelTier: "reviewer"}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal("create job failed")
	}
	order := core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, BaselineSHA: "head"}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal("create order failed")
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: id, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"head_sha": "head"})}); err != nil {
		t.Fatal("append failed")
	}
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{Number: 41, State: "open", Mergeable: "MERGEABLE", HeadSHA: "head", BaseSHA: "base"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { return nil }
	d.ReadCommitChecks = func(context.Context, string, string) (github.CheckStatus, error) {
		return github.CheckStatus{Checks: []github.Check{{Name: "e2e", State: github.CheckFailed}}}, nil
	}
	review := pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "approved"}
	if err := d.ApplyExternalReviewPinned(ctx, task, job, review, order.ID, "review-session", "reviewer", []core.ServedRequirementContext{}, emptyGovernanceAuthority()); err != nil {
		t.Fatal("verdict failed")
	}
}

func TestNotificationHookCheckHoldOpensOnce(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	routing, jobs := &notifyStore{}, &jobRecorder{}
	d.Notifications = notificationService(st, routing, jobs)
	installWatch(t, d.Notifications)

	approvedWithFailedCheck(t, d, st, ctx, "held")
	got := jobs.forTask("held")
	if len(got) != 1 || got[0].kind != "email_send" || !strings.Contains(got[0].key, ":task:held:check_hold:event-") {
		t.Fatalf("check hold emails = %d, want one keyed by the hold's opening event", len(got))
	}
	email := got[0].args.(queue.EmailSendArgs)
	if email.RecipientUserID != "op" || !strings.Contains(email.Text, "https://conveyor.example.test/w/test/tasks/held") {
		t.Fatalf("check hold email names no recipient or no task link")
	}
	// A later read that finds the same hold appends nothing, and one that
	// changes the hold keeps the same open reason: neither notifies.
	current, err := st.GetTask(ctx, "held")
	if err != nil {
		t.Fatal("read task failed")
	}
	if err := d.recordCheckHold(ctx, current, "head", nil, nextaction.CheckHoldStuck, nil, ""); err != nil {
		t.Fatal("second hold append failed")
	}
	if len(jobs.forTask("held")) != 1 {
		t.Fatalf("a hold that stayed open notified again")
	}
}

// The same check hold routes by the task's subscriptions: under the all
// scope a person with no row is notified, and a person who unsubscribed
// from the task is not; under the subscribed scope a person with no row is
// not notified (req-operator-notifications AC-3.2, AC-5.1;
// component-operator-notifications invariant 6).
func TestNotificationHookCheckHoldFollowsTheSubscriptionRows(t *testing.T) {
	cases := []struct {
		label string
		scope string
		state string
		want  int
	}{
		{"all, no row", notifications.ScopeAll, "", 1},
		{"all, unsubscribed", notifications.ScopeAll, store.TaskSubscriptionUnsubscribed, 0},
		{"subscribed, no row", notifications.ScopeSubscribed, "", 0},
		{"subscribed, unsubscribed", notifications.ScopeSubscribed, store.TaskSubscriptionUnsubscribed, 0},
	}
	for _, c := range cases {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
		st := store.NewMemory()
		d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
		routing, jobs := &notifyStore{}, &jobRecorder{}
		routing.prefs = store.NotificationPreferences{Version: 1, Categories: map[string]string{notifications.CategoryFailures: notifications.ModeImmediate}, DefaultTaskScope: c.scope}
		routing.setState("held", c.state)
		d.Notifications = notificationService(st, routing, jobs)
		installWatch(t, d.Notifications)
		approvedWithFailedCheck(t, d, st, ctx, "held")
		if got := len(jobs.forTask("held")); got != c.want {
			t.Errorf("%s: check hold emails = %d, want %d", c.label, got, c.want)
		}
	}
}

func TestNotificationHookDisabledMailReadsNothing(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	routing, jobs := &notifyStore{}, &jobRecorder{}
	d.Notifications = notificationService(st, routing, jobs)
	d.Notifications.MailEnabled = false
	installWatch(t, d.Notifications)
	approvedWithFailedCheck(t, d, st, ctx, "quiet")
	if routing.calls != 0 || len(jobs.jobs) != 0 {
		t.Fatalf("disabled mail made %d routing reads and %d enqueues", routing.calls, len(jobs.jobs))
	}
	current, err := st.GetTask(ctx, "quiet")
	if err != nil || current.State != core.TaskApproved {
		t.Fatalf("the verdict did not commit as before with mail disabled")
	}
}

func TestNotificationHookHeldUntilTheTaskLockIsReleased(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	routing, jobs := &notifyStore{}, &jobRecorder{}
	d.Notifications = notificationService(st, routing, jobs)
	// Reach an approved task whose hold then clears, with mail off.
	d.Notifications.MailEnabled = false
	approvedWithFailedCheck(t, d, st, ctx, "locked")
	task, err := st.GetTask(ctx, "locked")
	if err != nil {
		t.Fatal("read task failed")
	}
	if err := d.clearCheckHold(ctx, task, "head", &nextaction.CheckHold{Reason: nextaction.CheckHoldFailed}, "success"); err != nil {
		t.Fatal("clear the hold failed")
	}
	d.Notifications.MailEnabled = true
	var insideLock int
	err = d.withTaskSideEffectLock(ctx, task.ID, func(locked context.Context) error {
		if err := d.recordCheckHold(locked, task, "head", nil, nextaction.CheckHoldFailed, []github.Check{{Name: "e2e", State: github.CheckFailed}}, ""); err != nil {
			return err
		}
		insideLock = len(jobs.forTask("locked"))
		return nil
	})
	if err != nil {
		t.Fatal("locked write failed")
	}
	if insideLock != 0 || len(jobs.forTask("locked")) != 1 {
		t.Fatalf("emails inside the lock = %d, after it = %d, want 0 and 1", insideLock, len(jobs.forTask("locked")))
	}
}

func TestNotificationDigestRegistrationAndWorker(t *testing.T) {
	d := &Dispatcher{}
	var digest *queue.Registration
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		if registration.Kind == "notification_digest" {
			digest = &registration
		}
	}
	if digest == nil || digest.HideKeyInLogs || digest.Handle == nil {
		t.Fatal("notification_digest is not registered with its key shown in logs")
	}
	// A nil service completes the job with no read.
	raw, _ := json.Marshal(queue.NotificationDigestArgs{WorkspaceID: "test", UserID: "op", WindowKey: "hourly@2026-12-08T11Z"})
	if err := digest.Handle(t.Context(), queue.Job{WorkspaceID: "test", Kind: "notification_digest", Args: raw}); err != nil {
		t.Fatal("a nil notification service did not complete the job")
	}
	if err := digest.Handle(t.Context(), queue.Job{WorkspaceID: "test", Kind: "notification_digest", Args: json.RawMessage(`{`)}); err != nil {
		t.Fatal("job data that does not decode did not complete the job")
	}

	routing, jobs := &notifyStore{}, &jobRecorder{}
	d.Notifications = notificationService(store.NewMemory(), routing, jobs)
	due := time.Now().UTC().Add(-time.Minute)
	routing.entries = []store.NotificationDigestEntry{{ID: "e1", UserID: "op", WorkspaceID: "test", Category: notifications.CategoryCompletions, SourceEventKey: "test:task:t1:merged:event-1", SubjectType: notifications.SubjectTask, SubjectID: "t1", Title: "Merged task", Summary: "The task merged.", DeliverAfter: due}}
	foreign, _ := json.Marshal(queue.NotificationDigestArgs{WorkspaceID: "other", UserID: "op", WindowKey: "w", DeliverAfter: due})
	if err := digest.Handle(t.Context(), queue.Job{WorkspaceID: "test", Kind: "notification_digest", Args: foreign}); err != nil || routing.calls != 0 {
		t.Fatal("job data that names another workspace was read")
	}
	valid, _ := json.Marshal(queue.NotificationDigestArgs{WorkspaceID: "test", UserID: "op", WindowKey: "hourly@w", DeliverAfter: due})
	// Data that names another person or window than the job's own stream
	// completes with no read.
	if err := digest.Handle(t.Context(), queue.Job{WorkspaceID: "test", ID: "job/notification_digest:someone:hourly@w@1", Kind: "notification_digest", Args: valid}); err != nil || routing.calls != 0 {
		t.Fatal("job data that names another stream was read")
	}
	if err := digest.Handle(t.Context(), queue.Job{WorkspaceID: "test", ID: "job/notification_digest:op:hourly@w@1", Kind: "notification_digest", Args: valid}); err != nil {
		t.Fatal("the digest flush failed")
	}
	if len(jobs.jobs) != 1 || jobs.jobs[0].key != "digest:op:hourly@w" || jobs.jobs[0].workspace != "test" {
		t.Fatalf("digest emails = %d, want one keyed by the person and window in the envelope workspace", len(jobs.jobs))
	}
}

func TestNotificationRecipientCheckSeam(t *testing.T) {
	routing := &notifyStore{}
	service := notificationService(store.NewMemory(), routing, &jobRecorder{})
	cases := []struct {
		label      string
		removed    bool
		readErr    error
		workspaces []string
		allowed    bool
		wantErr    bool
	}{
		{"member", false, nil, []string{"test"}, true, false},
		{"removed member", true, nil, []string{"test"}, false, false},
		{"one of two workspaces not viewable", false, nil, []string{"test", "other"}, false, false},
		{"read failure is transient", false, errors.New("read failed"), []string{"test"}, false, true},
	}
	for _, c := range cases {
		routing.removed, routing.readErr = c.removed, c.readErr
		allowed, err := service.CheckRecipient(t.Context(), "op", c.workspaces)
		if allowed != c.allowed || (err != nil) != c.wantErr {
			t.Errorf("%s: allowed=%v err=%v", c.label, allowed, err != nil)
		}
	}
}

// lockTrackingStore reports whether a task side-effect lock is held, and,
// when taken is set, whether one was taken yet.
type lockTrackingStore struct {
	store.Store
	held  *atomic.Bool
	taken *atomic.Bool
}

func (s lockTrackingStore) WithTaskSideEffectLock(ctx context.Context, id string, fn func(context.Context) error) error {
	return s.Store.WithTaskSideEffectLock(ctx, id, func(locked context.Context) error {
		if s.taken != nil {
			s.taken.Store(true)
		}
		s.held.Store(true)
		defer s.held.Store(false)
		return fn(locked)
	})
}

// The check-status deadline fires under the task lock and appends a hold.
// Its notification is routed after that lock is released, so the recipient
// reads and the queue append run outside the lock (review finding 3;
// approved plan, item 4: "The hook runs outside the existing transaction and
// side-effect lock").
func TestNotificationHookDeadlineHoldRoutesAfterTheLock(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	if err := st.BindTaskApproval(ctx, task.ID, "head"); err != nil {
		t.Fatal("bind approval failed")
	}
	due := time.Now().UTC().Add(-time.Minute)
	pending := core.Event{TaskID: task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": "head", "reason": "pending"})}
	if _, err := st.RecordCheckStatusDeadline(ctx, task.ID, "head", due, pending); err != nil {
		t.Fatal("record deadline failed")
	}
	d.ReadCommitChecks = func(context.Context, string, string) (github.CheckStatus, error) {
		return github.CheckStatus{Checks: []github.Check{{Name: "e2e", State: github.CheckFailed}}}, nil
	}
	held, taken := &atomic.Bool{}, &atomic.Bool{}
	d.Store = lockTrackingStore{Store: st, held: held, taken: taken}
	routing, jobs := &notifyStore{held: held}, &jobRecorder{}
	d.Notifications = notificationService(st, routing, jobs)
	var underLock, reads, readsUnderLock, readsBeforeLock atomic.Int32
	readTask := d.Notifications.Tasks
	d.Notifications.Tasks = func(ctx context.Context, taskID string, now time.Time) (notifications.TaskState, error) {
		reads.Add(1)
		if held.Load() {
			readsUnderLock.Add(1)
		}
		if !taken.Load() {
			readsBeforeLock.Add(1)
		}
		return readTask(ctx, taskID, now)
	}
	enqueue := jobs.enqueue
	d.Notifications.Enqueue = func(ctx context.Context, workspace, kind, key string, args any, max int, now, at time.Time) (bool, error) {
		if held.Load() {
			underLock.Add(1)
		}
		return enqueue(ctx, workspace, kind, key, args, max, now, at)
	}
	if err := d.ApplyDueCheckStatusDeadlines(ctx); err != nil {
		t.Fatal("deadline pass failed")
	}
	got := jobs.forTask(task.ID)
	if len(got) != 1 || !strings.Contains(got[0].key, ":check_hold:event-") {
		t.Fatalf("deadline hold emails = %d, want one check_hold", len(got))
	}
	if underLock.Load() != 0 {
		t.Fatalf("the deadline hold was queued while the task lock was held")
	}
	// The hook's task and occurrence read and its routing reads also wait
	// for the release (review finding 3, round 2).
	if reads.Load() == 0 || readsUnderLock.Load() != 0 || routing.underLock != 0 {
		t.Fatalf("hook task reads = %d, under the lock = %d, routing reads under the lock = %d; want reads only after the release", reads.Load(), readsUnderLock.Load(), routing.underLock)
	}
	// The stall comparison's read before the write is taken before the lock
	// (operator decision of 2026-12-08: "The first read is taken before the
	// task lock, so nothing of the hook runs under the lock").
	if readsBeforeLock.Load() != 1 || reads.Load() != 2 {
		t.Fatalf("hook reads before the lock = %d of %d, want one before the lock and one after the release", readsBeforeLock.Load(), reads.Load())
	}
}

// A hold opens on a task "op" holds no subscription row on. Before the hook
// reads the task, after the lock is released, "op" is assigned the task, and
// the assignment subscribes "op". Routing reads the task's subscriptions
// when it routes the occurrence, so "op", who chose subscribed, is
// notified; a person with no row would not be (req-operator-notifications
// AC-3.2, AC-5.3; component-operator-notifications invariant 6). The
// assignee no longer decides the task scope by itself.
func TestNotificationHookRoutesByTheSubscriptionsAtRouting(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	for _, user := range []string{"op", "other"} {
		if err := store.SetMemoryWorkspaceMember(st, "test", user, true); err != nil {
			t.Fatal("add member failed")
		}
	}
	if err := st.BindTaskApproval(ctx, task.ID, "head"); err != nil {
		t.Fatal("bind approval failed")
	}
	due := time.Now().UTC().Add(-time.Minute)
	pending := core.Event{TaskID: task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": "head", "reason": "pending"})}
	if _, err := st.RecordCheckStatusDeadline(ctx, task.ID, "head", due, pending); err != nil {
		t.Fatal("record deadline failed")
	}
	d.ReadCommitChecks = func(context.Context, string, string) (github.CheckStatus, error) {
		return github.CheckStatus{Checks: []github.Check{{Name: "e2e", State: github.CheckFailed}}}, nil
	}
	routing, jobs := &notifyStore{}, &jobRecorder{}
	routing.prefs = store.NotificationPreferences{Version: 1, Categories: map[string]string{notifications.CategoryFailures: notifications.ModeImmediate}, DefaultTaskScope: notifications.ScopeSubscribed}
	routing.setState(task.ID, "")
	d.Notifications = notificationService(st, routing, jobs)
	readTask := d.Notifications.Tasks
	assigned, reads := false, 0
	d.Notifications.Tasks = func(ctx context.Context, taskID string, now time.Time) (notifications.TaskState, error) {
		// The first read is the stall comparison's read before the lock;
		// the second is the hook's read after the release.
		reads++
		if reads == 2 && !assigned {
			assigned = true
			assignCtx := taskops.WithAssignmentHook(ctx, routingSubscriptions(routing).AssignmentHook())
			if _, err := taskops.New(st).SetAssignee(assignCtx, taskID, "op"); err != nil {
				return notifications.TaskState{}, err
			}
		}
		return readTask(ctx, taskID, now)
	}
	if err := d.ApplyDueCheckStatusDeadlines(ctx); err != nil {
		t.Fatal("deadline pass failed")
	}
	if state, _ := routing.state(task.ID); state != store.TaskSubscriptionSubscribed {
		t.Fatal("the assignment between the commit and the read did not subscribe its assignee")
	}
	got := jobs.forTask(task.ID)
	if !assigned || len(got) != 1 || !strings.Contains(got[0].key, ":check_hold:event-") {
		t.Fatalf("emails to the person subscribed at routing = %d, want one check_hold", len(got))
	}
}

// The order clock times out a claimed order whose execution deadline passed,
// for the store's own read clock too: the read before the write already
// projects the claimed order as timed out (store.ProjectWorkOrderAt), so the
// task reads as stalled before the write. That was a change of time alone;
// the clock's write commits work_order.timed_out, the listed write that
// opens the stall, so it notifies once. A second pass that commits nothing
// notifies nobody (component-operator-notifications invariant 13; CodeRabbit
// threads on taskops.go:305 and router.go:934; approved plan, hook map row
// stalled: "After any qualifying order-clock timeout").
func TestNotificationHookExecutionTimeoutNotifiesTheStall(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	routing, jobs := &notifyStore{}, &jobRecorder{}
	service := notificationService(st, routing, jobs)
	installWatch(t, service)
	now := time.Now().UTC()
	task := core.Task{ID: "timeout", Workspace: "test", Repo: "app", Title: "Timeout", State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: now}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal("create task failed")
	}
	job := core.Job{ID: "timeout-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal("create job failed")
	}
	// The order already used its automatic recoveries in the window, so the
	// timeout leaves a stall instead of a scheduled recovery.
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour),
		AutomaticRecoveryCount: 99, AutomaticRecoveryWindowStartedAt: now}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal("create order failed")
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{ClaimantID: "agent", SessionID: "s1", ClientToken: "token", Lease: 72 * time.Hour, ExecutionTimeout: time.Millisecond})
	if err != nil {
		t.Fatal("claim failed")
	}
	time.Sleep(20 * time.Millisecond)
	atClaim, err := notifications.StoreTaskStates(st, nil)(ctx, task.ID, claimed.ExecutionStartedAt)
	if err != nil || atClaim.Reason == "stalled" {
		t.Fatalf("the task stalled at the claim clock: state=%+v err=%v", atClaim, err)
	}
	before, err := notifications.StoreTaskStates(st, nil)(ctx, task.ID, time.Now().UTC())
	if err != nil || before.Reason != "stalled" || !before.StallByClock {
		t.Fatalf("the read before the clock write does not already project the stall by the clock")
	}
	later := time.Now().UTC()
	if _, err := taskops.New(st).TickOrderClock(ctx, later); err != nil {
		t.Fatal("order clock failed")
	}
	got := jobs.forTask(task.ID)
	if len(got) != 1 || !strings.Contains(got[0].key, ":task:timeout:stalled:stall-timeout-implement-1-event-") {
		t.Fatalf("execution timeout emails = %d, want one stalled", len(got))
	}
	// Once the clock write stored the timeout, the stall is no longer by the
	// clock, so a later clock event on the same order would leave it open
	// (CodeRabbit thread on router.go:965).
	stored, err := notifications.StoreTaskStates(st, nil)(ctx, task.ID, time.Now().UTC())
	if err != nil || stored.Reason != "stalled" || stored.StallByClock {
		t.Fatalf("the stored stall still reads as one by the clock")
	}
	// A second pass that changes nothing notifies nobody.
	if _, err := taskops.New(st).TickOrderClock(ctx, later.Add(time.Hour)); err != nil {
		t.Fatal("second order clock failed")
	}
	if len(jobs.forTask(task.ID)) != 1 {
		t.Fatalf("an unchanged stall notified again")
	}
}

// The assignee case through the store-backed reader (review finding 2,
// round 3; operator answer of 2026-12-08: notifications read a task with the
// same inputs the inbox uses, so this case notifies nobody today and starts
// to notify on the day the product supplies the live-claimant list). Each
// write runs outside any task lock, so both reads do too.
func TestStoreBackedAssigneeStallFollowsTheClaimantInput(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	now := time.Now().UTC()
	setup := func(t *testing.T) (store.Store, string) {
		st := store.NewMemory()
		task := core.Task{ID: "assigned", Workspace: "test", Repo: "app", Title: "Assigned", State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: now}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal("create task failed")
		}
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal("create job failed")
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
			t.Fatal("create order failed")
		}
		for _, user := range []string{"here", "away"} {
			if err := store.SetMemoryWorkspaceMember(st, "test", user, true); err != nil {
				t.Fatal("add member failed")
			}
		}
		return st, job.ID
	}
	assign := func(t *testing.T, service *notifications.Router, st store.Store, user string) {
		taskops.InstallWatch(service.WatchTasks)
		defer taskops.InstallWatch(nil)
		if _, err := taskops.New(st).SetAssignee(ctx, "assigned", user); err != nil {
			t.Fatalf("assign failed: %v", err)
		}
	}

	// With the product's inputs no read projects an assignee outside a
	// claimant view, so the committed assignment notifies nobody today.
	st, _ := setup(t)
	jobs := &jobRecorder{}
	service := notificationService(st, &notifyStore{}, jobs)
	assign(t, service, st, "away")
	if len(jobs.forTask("assigned")) != 0 {
		t.Fatalf("an assignment notified with the product's inputs")
	}

	// The same committed change, read with a live-claimant view supplied
	// through the reader's inputs, turns the stall on and notifies once.
	st, order := setup(t)
	view := &nextaction.ClaimantView{UserIDs: []string{"here"}}
	jobs = &jobRecorder{}
	service = notificationService(st, &notifyStore{}, jobs)
	service.Tasks = notifications.StoreTaskStatesWith(st, func(context.Context) store.NextActionOptions {
		return store.NextActionOptions{LiveClaimants: view}
	})
	assign(t, service, st, "here")
	if len(jobs.forTask("assigned")) != 0 {
		t.Fatalf("an assignment to a live claimant notified")
	}
	assign(t, service, st, "away")
	emails := jobs.forTask("assigned")
	if len(emails) != 1 || !strings.Contains(emails[0].key, ":stalled:stall-"+order+"-event-") {
		t.Fatalf("stall emails after an assignment outside the claimant view = %d, want 1", len(emails))
	}
	// The caller view the inbox's statement read adds (the caller's
	// capabilities and user ID, and the merge-readiness peek) changes no
	// part of what the hook and the flush read: the reason, the order, and
	// the stall reason.
	hookOpts := store.NextActionOptions{Now: now, CompactOnly: true, LiveClaimants: view}
	inboxOpts := store.NextActionOptions{Now: now, LiveClaimants: view, CallerUserID: "op",
		Capabilities: map[core.Capability]bool{core.CapabilityOperateGates: true, core.CapabilityConfirmDocuments: true, core.CapabilityRecoverWork: true},
		MergeReadiness: func(context.Context, core.Task) *nextaction.MergeReadiness {
			return &nextaction.MergeReadiness{State: "ready", Summary: "ready"}
		}}
	fromHook, err := store.ReadNextAction(ctx, st, "assigned", hookOpts)
	if err != nil {
		t.Fatal("hook read failed")
	}
	fromInbox, err := store.ReadNextAction(ctx, st, "assigned", inboxOpts)
	if err != nil {
		t.Fatal("inbox read failed")
	}
	if fromHook.Kind != nextaction.KindStalled || fromHook.Kind != fromInbox.Kind || fromHook.Details.StallReason != fromInbox.Details.StallReason ||
		fromHook.CurrentOrder == nil || fromInbox.CurrentOrder == nil || fromHook.CurrentOrder.ID != fromInbox.CurrentOrder.ID {
		t.Fatalf("the inbox's caller view changed the reason, order, or stall reason")
	}

	// A change of claimant availability alone commits no write and sends
	// nothing; a later write that commits an unrelated event finds the task
	// already stalled before it, and sends nothing either.
	st, _ = setup(t)
	jobs = &jobRecorder{}
	service = notificationService(st, &notifyStore{}, jobs)
	view = &nextaction.ClaimantView{UserIDs: []string{"here"}}
	service.Tasks = notifications.StoreTaskStatesWith(st, func(context.Context) store.NextActionOptions {
		return store.NextActionOptions{LiveClaimants: view}
	})
	assign(t, service, st, "here")
	view.UserIDs = nil
	watched, done := service.WatchTasks(ctx, "assigned")
	err = st.AppendEvent(watched, core.Event{TaskID: "assigned", Kind: "task.note", Payload: core.JSONPayload(map[string]any{})})
	done(err)
	if err != nil {
		t.Fatal("append failed")
	}
	if len(jobs.forTask("assigned")) != 0 {
		t.Fatalf("a change of claimant availability notified")
	}
}

// Commit-error markers of the dispatcher (component-operator-notifications
// v4 invariant 17; plan v3 proposals B and D). An act that committed a write
// and then failed returns its marker, whose text and errors.Is/As matches are
// the underlying error's; an act that failed before any write returns the
// plain error.

var errAfterCommit = errors.New("injected failure after the commit")

// commitFailureStore arms itself when the write named by armOn succeeds,
// and then fails the call named by failOn. armed set from the start fails
// failOn before any write.
type commitFailureStore struct {
	mergeIdentityStore
	mu     sync.Mutex
	armed  bool
	armOn  string // "record", "spec", "transition", "bind"
	failOn string // "ratings", "apply", "bind", "get"
}

func (s *commitFailureStore) arm(on string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.armOn == on {
		s.armed = true
	}
}

func (s *commitFailureStore) fails(call string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.armed && s.failOn == call
}

func (s *commitFailureStore) RecordTaskApproval(ctx context.Context, approval core.TaskApproval) (core.TaskApproval, bool, error) {
	recorded, created, err := s.mergeIdentityStore.RecordTaskApproval(ctx, approval)
	if err == nil && created {
		s.arm("record")
	}
	return recorded, created, err
}

func (s *commitFailureStore) ListRiskRatingsForTasks(ctx context.Context, ids []string) (map[string][]core.RiskRating, error) {
	if s.fails("ratings") {
		return nil, errAfterCommit
	}
	return s.mergeIdentityStore.ListRiskRatingsForTasks(ctx, ids)
}

func (s *commitFailureStore) ApproveSpecVersion(ctx context.Context, taskID string, version int) error {
	err := s.mergeIdentityStore.ApproveSpecVersion(ctx, taskID, version)
	if err == nil {
		s.arm("spec")
	}
	return err
}

func (s *commitFailureStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if s.fails("apply") {
		return core.Task{}, errAfterCommit
	}
	task, err := s.mergeIdentityStore.ApplyTaskCommand(ctx, lease, id, command)
	if err == nil {
		s.arm("transition")
	}
	return task, err
}

func (s *commitFailureStore) BindTaskApproval(ctx context.Context, id, head string) error {
	if s.fails("bind") {
		return errAfterCommit
	}
	err := s.mergeIdentityStore.BindTaskApproval(ctx, id, head)
	if err == nil {
		s.arm("bind")
	}
	return err
}

func (s *commitFailureStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	if s.fails("get") {
		return core.Task{}, errAfterCommit
	}
	return s.mergeIdentityStore.GetTask(ctx, id)
}

// failingOn installs a commitFailureStore as the dispatcher's store.
func failingOn(d *Dispatcher, st store.Store, armOn, failOn string, armed bool) {
	d.Store = &commitFailureStore{mergeIdentityStore: mergeIdentityStore{st}, armOn: armOn, failOn: failOn, armed: armed}
}

// requireMarker checks that err carries marker (a pointer to a pointer of a
// marker type) exactly when committed, and that the marker keeps the
// underlying error's text and match.
func requireMarker(t *testing.T, label string, err error, marker any, committed bool, underlying error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error", label)
	}
	if got := errors.As(err, marker); got != committed {
		t.Fatalf("%s: marker present = %v, want %v (err=%v)", label, got, committed, err)
	}
	if underlying != nil && !errors.Is(err, underlying) {
		t.Fatalf("%s: the underlying error is not reachable through %T", label, err)
	}
}

func approvalCountIn(t *testing.T, st store.Store, ctx context.Context, taskID string) int {
	t.Helper()
	approvals, err := st.ListTaskApprovals(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return len(approvals)
}

func eventsOf(t *testing.T, st store.Store, ctx context.Context, taskID, kind string) int {
	t.Helper()
	count, err := st.CountEvents(ctx, taskID, kind)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func TestApprovalRecordedErrorFollowsOnlyARecordedApproval(t *testing.T) {
	for _, committed := range []bool{true, false} {
		ctx, st, task, d, _ := riskGateFixture(t, "approval-marker", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 2})
		failingOn(d, st, "record", "ratings", !committed)
		_, err := d.RecordApproval(ctx, task, gateOperator, gateHead)
		var recorded *ApprovalRecordedError
		requireMarker(t, "record approval", err, &recorded, committed, errAfterCommit)
		if err.Error() != errAfterCommit.Error() {
			t.Fatalf("the marker changed the error text: %q", err.Error())
		}
		want := map[bool]int{true: 1, false: 0}[committed]
		if approvalCountIn(t, st, ctx, task.ID) != want || eventsOf(t, st, ctx, task.ID, "risk.approval_recorded") != want {
			t.Fatalf("committed=%v: approvals=%d events=%d, want %d", committed, approvalCountIn(t, st, ctx, task.ID), eventsOf(t, st, ctx, task.ID, "risk.approval_recorded"), want)
		}
	}
}

func TestMergeAttemptRecordedErrorAtTheGate(t *testing.T) {
	// After a recorded approval whose evaluation failed.
	for _, committed := range []bool{true, false} {
		ctx, st, task, d, forge := riskGateFixture(t, "gate-approval-marker", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 2})
		failingOn(d, st, "record", "ratings", false)
		if !committed {
			// The readiness read refuses before any approval is recorded.
			forge.pr.Mergeable = "BLOCKED"
		}
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		var attempted *MergeAttemptRecordedError
		var recorded *ApprovalRecordedError
		requireMarker(t, "gate approval", err, &attempted, committed, nil)
		if errors.As(err, &recorded) != committed || approvalCountIn(t, st, ctx, task.ID) != map[bool]int{true: 1, false: 0}[committed] || forge.merges != 0 {
			t.Fatalf("committed=%v: approval marker or row wrong (err=%v)", committed, err)
		}
	}
	// After merge.requested: refused, unconfirmed, and the precommit
	// readiness refusal.
	for _, c := range []struct {
		label      string
		answer     func(*github.PullRequest) error
		mergeable  string
		underlying error
		committed  bool
	}{
		{"refused", func(*github.PullRequest) error {
			return github.StatusError(405, errors.New("405 not mergeable"))
		}, "MERGEABLE", ErrGateMergeRefused, true},
		{"unconfirmed", func(*github.PullRequest) error { return nil }, "MERGEABLE", ErrGateMergeUnconfirmed, true},
		{"not ready", nil, "BLOCKED", nil, false},
	} {
		ctx, st, task, d, forge := gateMergeFixture(t, "gate-request-marker")
		forge.answer, forge.pr.Mergeable = c.answer, c.mergeable
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		var attempted *MergeAttemptRecordedError
		requireMarker(t, c.label, err, &attempted, c.committed, c.underlying)
		requested := eventsOf(t, st, ctx, task.ID, "merge.requested")
		failed := eventsOf(t, st, ctx, task.ID, "merge.failed")
		if c.committed != (requested == 1 && failed == 1) {
			t.Fatalf("%s: merge.requested=%d merge.failed=%d", c.label, requested, failed)
		}
	}
}

func TestMergeAttemptRecordedErrorOnTheApprovedTaskMerge(t *testing.T) {
	// After merge.requested: the forge refuses; before it, the pull request
	// is not open.
	for _, committed := range []bool{true, false} {
		ctx, st, task, d := approvedMergeFixture(t, "acme/app")
		d.Store = mergeIdentityStore{st}
		state := map[bool]string{true: "open", false: "closed"}[committed]
		d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
			return github.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: state, Mergeable: "MERGEABLE", BaseSHA: "base-sha", HeadSHA: "head-sha"}, nil
		}
		d.RequestMerge = func(context.Context, string, int) error {
			return github.StatusError(405, errors.New("405 not mergeable"))
		}
		err := d.MergeApprovedTask(ctx, task, gateOperator)
		var attempted *MergeAttemptRecordedError
		requireMarker(t, "approved merge request", err, &attempted, committed, nil)
		if (eventsOf(t, st, ctx, task.ID, "merge.requested") == 1) != committed {
			t.Fatalf("committed=%v: merge.requested count wrong", committed)
		}
	}
	// After a recorded approval whose evaluation failed.
	ctx, st, task, d, _ := riskGateFixture(t, "approved-approval-marker", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 2})
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskInterventionApproveReview}); err != nil {
		t.Fatal(err)
	}
	task, _ = st.GetTask(ctx, task.ID)
	failingOn(d, st, "record", "ratings", false)
	err := d.MergeApprovedTask(ctx, task, gateOperator)
	var attempted *MergeAttemptRecordedError
	var recorded *ApprovalRecordedError
	requireMarker(t, "approved merge approval", err, &attempted, true, errAfterCommit)
	if !errors.As(err, &recorded) || approvalCountIn(t, st, ctx, task.ID) != 1 {
		t.Fatalf("the recorded approval was not carried (err=%v)", err)
	}
}

func TestConflictFixRecordedErrorFollowsTheBlockedEvent(t *testing.T) {
	// The blocked event commits, then the pull request is not conflicting.
	ctx, st, task, d := approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: "new-head"}, nil
	}
	_, err := d.DispatchConflictFix(ctx, task)
	var fixRecorded *ConflictFixRecordedError
	requireMarker(t, "not conflicting", err, &fixRecorded, true, ErrPullRequestNotConflicting)
	if eventsOf(t, st, ctx, task.ID, "merge.blocked") != 1 {
		t.Fatal("the blocked event did not persist")
	}
	// The same episode already stands: this act appends nothing, so the
	// same failure carries no marker.
	_, err = d.DispatchConflictFix(ctx, task)
	requireMarker(t, "standing episode", err, &fixRecorded, false, ErrPullRequestNotConflicting)

	// The blocked event commits, then an interrupted review admits no order.
	ctx, st, task, d = approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	interrupted := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired, CreatedAt: time.Now().UTC()}
	if err := storetest.For(st).CreateWorkOrder(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{Number: 12, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
	}
	order, err := d.DispatchConflictFix(ctx, task)
	requireMarker(t, "not dispatched", err, &fixRecorded, true, ErrConflictFixNotDispatched)
	if order.ID != "" || err.Error() != ErrConflictFixNotDispatched.Error() || eventsOf(t, st, ctx, task.ID, "merge.blocked") != 1 {
		t.Fatalf("not dispatched: order=%+v err=%q", order, err.Error())
	}

	// A failure before the blocked event carries no marker.
	ctx, st, task, d = approvedMergeFixtureWithScope(t, "acme/app", config.RefreshReviewNone)
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{}, errAfterCommit
	}
	_, err = d.DispatchConflictFix(ctx, task)
	requireMarker(t, "precommit", err, &fixRecorded, false, errAfterCommit)
	if eventsOf(t, st, ctx, task.ID, "merge.blocked") != 0 {
		t.Fatal("a precommit failure recorded a blocked event")
	}
}

func TestInterventionCommittedErrorFollowsTheFirstWrite(t *testing.T) {
	// The plan approval commits, then the plan transition fails.
	for _, committed := range []bool{true, false} {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
		st := store.NewMemory()
		task := core.Task{ID: "spec-marker", Workspace: "test", Repo: "app", State: core.TaskRunning, PolicyVersion: 1, CreatedAt: time.Now()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "## Approach\n\nDo it."})
		if err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: task.ID + "-spec-1", TaskID: task.ID, Stage: core.StageSpec, State: core.JobDone}
		if err = st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		gate, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true})
		if err != nil {
			t.Fatal(err)
		}
		d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app"}}}, nil)
		if committed {
			failingOn(d, st, "spec", "apply", false)
		} else {
			// The plan version read fails before the approval.
			failingOn(d, st, "", "get", true)
		}
		err = d.HandleIntervention(ctx, gate.Task, job, core.Intervention{Action: core.InterventionApprove, ReasonCode: "approved"})
		var interventionCommitted *InterventionCommittedError
		requireMarker(t, "plan approval", err, &interventionCommitted, committed, errAfterCommit)
		approved, _, _ := st.GetLatestSpecVersion(ctx, task.ID)
		if approved.Approved != committed || approved.Version != spec.Version {
			t.Fatalf("committed=%v: plan version approved=%v", committed, approved.Approved)
		}
	}
	// The review approval at the merge gate: a failure after the transition,
	// after the bound approval, and before any write.
	for _, c := range []struct {
		label, armOn, failOn string
		armed, committed     bool
		state                core.TaskState
	}{
		{"after the transition", "transition", "bind", false, true, core.TaskApproved},
		{"after the bound approval", "bind", "get", false, true, core.TaskApproved},
		{"before any write", "", "apply", true, false, core.TaskAwaiting},
	} {
		ctx, st, task, d, _ := gateMergeFixture(t, "approve-marker")
		failingOn(d, st, c.armOn, c.failOn, c.armed)
		err := d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
		var interventionCommitted *InterventionCommittedError
		requireMarker(t, c.label, err, &interventionCommitted, c.committed, errAfterCommit)
		if err.Error() != errAfterCommit.Error() {
			t.Fatalf("%s: the marker changed the error text", c.label)
		}
		current, getErr := st.GetTask(ctx, task.ID)
		if getErr != nil || current.State != c.state {
			t.Fatalf("%s: task state = %s, want %s", c.label, current.State, c.state)
		}
	}
}
