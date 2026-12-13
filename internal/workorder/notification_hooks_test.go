package workorder

// Work-order writers call the notification hook after their commit
// (component-operator-notifications invariants 13 and 14): a checkpoint
// release opens agent_question, a plan revision request opens
// plan_revision, and a refused write notifies nobody. Failure messages
// print fixed labels and counts.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// hookRouting serves one operator, "op", in every workspace.
type hookRouting struct{}

func (hookRouting) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, nil
}
func (hookRouting) PutNotificationPreferences(context.Context, string, int64, store.NotificationPreferences) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, nil
}
func (hookRouting) InsertNotificationDigestEntry(context.Context, store.NotificationDigestEntry) (bool, error) {
	return true, nil
}
func (hookRouting) ListDueNotificationDigestEntries(context.Context, string, time.Time) ([]store.NotificationDigestEntry, error) {
	return nil, nil
}
func (hookRouting) MarkNotificationDigestEntriesDelivered(context.Context, string, []string, time.Time) ([]string, error) {
	return nil, nil
}
func (hookRouting) ListNotificationRecipients(context.Context, string) ([]store.NotificationRecipient, error) {
	return []store.NotificationRecipient{{UserID: "op", Email: "op@example.test", Role: core.WorkspaceRoleOperator}}, nil
}

// The four task subscription methods complete NotificationStore. Routing
// reads none of them until the routing task 261210-9663d9 lands.
func (hookRouting) GetTaskSubscription(context.Context, string, string, string) (store.TaskSubscription, bool, error) {
	return store.TaskSubscription{}, false, nil
}
func (hookRouting) ListTaskSubscriptions(context.Context, string, string) ([]store.TaskSubscription, error) {
	return nil, nil
}
func (hookRouting) SetTaskSubscription(_ context.Context, workspaceID, taskID, userID, state string, at time.Time) (store.TaskSubscription, error) {
	return store.TaskSubscription{WorkspaceID: workspaceID, TaskID: taskID, UserID: userID, State: state, UpdatedAt: at}, nil
}
func (hookRouting) EnsureTaskSubscription(context.Context, string, string, string, bool, time.Time) error {
	return nil
}
func (hookRouting) GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error) {
	return core.CallerIdentity{ID: "op", Role: core.WorkspaceRoleOperator}, nil
}
func (hookRouting) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	return core.Workspace{ID: id, Name: id}, nil
}

type hookJobs struct {
	mu   sync.Mutex
	keys []string
}

func (h *hookJobs) enqueue(_ context.Context, _, _, key string, _ any, _ int, _, _ time.Time) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keys = append(h.keys, key)
	return true, nil
}

func (h *hookJobs) matching(part string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, key := range h.keys {
		if strings.Contains(key, part) {
			n++
		}
	}
	return n
}

// savedAllRouting is hookRouting with a saved set for "op": the operator's
// role defaults with the all task scope.
//
// Temporary until the routing task 261210-9663d9 lands: the unsaved task
// scope is subscribed (req-operator-notifications AC-1.2), and routing still
// filters subscribed by the assignee, so an unsaved "op" would receive a task
// category only for a task assigned to "op". The tasks of these hook tests
// have no assignee.
type savedAllRouting struct{ hookRouting }

func (savedAllRouting) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{Version: 1, Categories: notifications.DefaultCategories(true, true, true), DefaultTaskScope: notifications.ScopeAll,
		DigestCadence: notifications.CadenceDaily, DigestUTCHour: 9, WorkspaceTaskScopes: map[string]string{}}, nil
}

func withNotifications(service *Service, st store.Store) *hookJobs {
	jobs := &hookJobs{}
	now := func() time.Time { return time.Now().UTC() }
	service.Dispatcher = &dispatch.Dispatcher{Notifications: &notifications.Router{
		Store: savedAllRouting{}, Identities: hookRouting{}, MailEnabled: true, Enqueue: jobs.enqueue,
		Tasks: notifications.StoreTaskStates(st, nil), Now: now, Logf: func(string, ...any) {},
	}}
	return jobs
}

func TestNotificationHookCheckpointReleaseOpensAgentQuestion(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	jobs := withNotifications(service, st)
	now := time.Now().UTC()
	task := core.Task{ID: "hook-checkpoint", Workspace: "demo", Title: "Checkpoint", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal("create task failed")
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal("create job failed")
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal("create order failed")
	}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: "hook-session"}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "token", Lease: time.Minute}); err != nil {
		t.Fatal("claim failed")
	}
	// A release from another session is refused and notifies nobody.
	if _, err := service.ReleaseClaim(ctx, core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: "other"}, job.ID, core.WorkOrderRelease{SessionID: "other", Reason: "x"}); err == nil {
		t.Fatal("a release from another session succeeded")
	}
	if len(jobs.keys) != 0 {
		t.Fatalf("a refused release notified %d times", len(jobs.keys))
	}
	release := core.WorkOrderRelease{SessionID: claim.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Choose the storage for the new table."}}
	if _, err := service.ReleaseClaim(ctx, claim, job.ID, release); err != nil {
		t.Fatal("checkpoint release failed")
	}
	if got := jobs.matching(":task:hook-checkpoint:agent_question:event-"); got != 1 || len(jobs.keys) != 1 {
		t.Fatalf("checkpoint release emails = %d of %d, want one agent_question keyed by the release event", got, len(jobs.keys))
	}
}

func TestNotificationHookPlanRevisionRequest(t *testing.T) {
	ctx, st, service, order := newLifecycleService(t, "hook-plan-revision")
	ctx = store.WithWorkspace(ctx, "test")
	jobs := withNotifications(service, st)
	plan, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: order.TaskID, Content: "approved plan"})
	if err != nil {
		t.Fatal("create plan failed")
	}
	if err = st.ApproveSpecVersion(ctx, order.TaskID, plan.Version); err != nil {
		t.Fatal("approve plan failed")
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "session", ClientToken: "token", ClaimantID: "agent", Agent: "codex", Model: "gpt", Lease: time.Minute})
	if err != nil {
		t.Fatal("claim failed")
	}
	identity := core.WorkOrderClaimIdentity{ClaimantID: claimed.ClaimantID, SessionID: claimed.SessionID}
	if _, err = service.RequestPlanRevisionClaim(ctx, identity, order.ID, ""); err == nil {
		t.Fatal("a request with no rationale succeeded")
	}
	if _, err = service.RequestPlanRevisionClaim(ctx, identity, order.ID, "the approved plan names a type the merged code already declares"); err != nil {
		t.Fatal("plan revision request failed")
	}
	if got := jobs.matching(":plan_revision:event-"); got != 1 || len(jobs.keys) != 1 {
		t.Fatalf("plan revision emails = %d of %d, want one", got, len(jobs.keys))
	}
}

// submissionLockStore reports whether the task side-effect lock is held and
// whether one was taken yet.
type submissionLockStore struct {
	failingSubmissionStore
	held, taken *atomic.Bool
}

func (s submissionLockStore) WithTaskSideEffectLock(ctx context.Context, id string, fn func(context.Context) error) error {
	return s.failingSubmissionStore.WithTaskSideEffectLock(ctx, id, func(locked context.Context) error {
		s.taken.Store(true)
		s.held.Store(true)
		defer s.held.Store(false)
		return fn(locked)
	})
}

// The submission takes the task lock directly and advances the stage inside
// it, a write the plane's hook watches. The hook's read before the write is
// taken before the lock, and its read after the write, its routing, and its
// queue appends wait for the release (component-operator-notifications
// invariant 14; approved plan, item 4: "The hook runs outside the existing
// transaction and side-effect lock").
func TestNotificationHookSubmissionReadsNothingUnderTheLock(t *testing.T) {
	f := newDeltaFixture(t, "")
	held, taken := &atomic.Bool{}, &atomic.Bool{}
	f.service.Store = submissionLockStore{failingSubmissionStore: f.st.(failingSubmissionStore), held: held, taken: taken}
	var reads, readsUnderLock, readsBeforeLock, queuedUnderLock atomic.Int32
	read := notifications.StoreTaskStates(f.st, nil)
	jobs := &hookJobs{}
	router := &notifications.Router{
		Store: hookRouting{}, Identities: hookRouting{}, MailEnabled: true,
		Enqueue: func(ctx context.Context, workspace, kind, key string, args any, max int, now, at time.Time) (bool, error) {
			if held.Load() {
				queuedUnderLock.Add(1)
			}
			return jobs.enqueue(ctx, workspace, kind, key, args, max, now, at)
		},
		Tasks: func(ctx context.Context, taskID string, now time.Time) (notifications.TaskState, error) {
			reads.Add(1)
			if held.Load() {
				readsUnderLock.Add(1)
			}
			if !taken.Load() {
				readsBeforeLock.Add(1)
			}
			return read(ctx, taskID, now)
		},
		Now: func() time.Time { return time.Now().UTC() }, Logf: func(string, ...any) {},
	}
	f.dispatcher.Notifications = router
	taskops.InstallWatch(router.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	if _, err := f.submit(); err != nil {
		t.Fatalf("submission failed: %v", err)
	}
	if !taken.Load() || reads.Load() < 2 || readsBeforeLock.Load() < 1 || readsUnderLock.Load() != 0 || queuedUnderLock.Load() != 0 {
		t.Fatalf("hook reads = %d (before the lock %d, under it %d), queue writes under the lock = %d; want reads before the lock and after the release only", reads.Load(), readsBeforeLock.Load(), readsUnderLock.Load(), queuedUnderLock.Load())
	}
}

// The release that brings an order's dispatch failures to two turns the
// stall on, and only that release notifies; the first release leaves the
// task unstalled, and a later assignment on the stalled task leaves the
// stall open (operator decision of 2026-12-08; component-operator-
// notifications invariant 13: "A later write that leaves the same occurrence
// open notifies nobody").
func TestNotificationHookDispatchFailingStallsOnce(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	jobs := withNotifications(service, st)
	now := time.Now().UTC()
	task := core.Task{ID: "hook-dispatch", Workspace: "demo", Title: "Dispatch", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal("create task failed")
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal("create job failed")
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal("create order failed")
	}
	stalls := []int{0, 1}
	for i, want := range stalls {
		session := "hook-session-" + string(rune('a'+i))
		claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: session}
		// A failed attempt backs off for about a second before the next
		// claim.
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: session, ClientToken: "token", Lease: time.Minute})
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("claim %d failed: %v", i+1, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
		release := core.WorkOrderRelease{SessionID: session, Reason: "the build failed", FailureDetail: "attempt " + string(rune('a'+i)), Outcome: core.WorkOrderOutcomeChildFailure,
			AutomaticRetryLimit: 5, InitialRetryDelay: time.Nanosecond, MaximumRetryDelay: time.Nanosecond}
		if _, err := service.ReleaseClaim(ctx, claim, job.ID, release); err != nil {
			t.Fatalf("release %d failed: %v", i+1, err)
		}
		if got := jobs.matching(":task:hook-dispatch:stalled:stall-" + job.ID + "-event-"); got != want {
			t.Fatalf("after release %d stall emails = %d, want %d", i+1, got, want)
		}
	}
	taskops.InstallWatch(service.Dispatcher.Notifications.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	if err := store.SetMemoryWorkspaceMember(st, "demo", "usr-later", true); err != nil {
		t.Fatal("add member failed")
	}
	if _, err := taskops.New(st).SetAssignee(ctx, task.ID, "usr-later"); err != nil {
		t.Fatalf("assign failed: %v", err)
	}
	if got := jobs.matching(":stalled:"); got != 1 {
		t.Fatalf("stall emails after an assignment on the stalled task = %d, want 1", got)
	}
}
