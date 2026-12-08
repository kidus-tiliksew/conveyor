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
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// notifyStore is a counting routing store: one operator, "op", in the
// workspace "test", with no saved preferences.
type notifyStore struct {
	mu      sync.Mutex
	calls   int
	removed bool
	readErr error
	entries []store.NotificationDigestEntry
}

func (n *notifyStore) hit() { n.mu.Lock(); n.calls++; n.mu.Unlock() }

func (n *notifyStore) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	n.hit()
	return store.NotificationPreferences{}, nil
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

func notificationService(st store.Store, routing *notifyStore, jobs *jobRecorder) *notifications.Service {
	now := func() time.Time { return time.Now().UTC() }
	return &notifications.Service{
		Store: routing, Identities: routing, MailEnabled: true, PublicURL: "https://conveyor.example.test",
		Enqueue: jobs.enqueue, Tasks: notifications.StoreTaskStates(st), Now: now,
		Logf: func(string, ...any) {},
	}
}

// installWatch installs the plane hook for one test. The test runs alone, as
// no test here calls t.Parallel.
func installWatch(t *testing.T, service *notifications.Service) {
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
