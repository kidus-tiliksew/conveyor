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
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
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

func withNotifications(service *Service, st store.Store) *hookJobs {
	jobs := &hookJobs{}
	now := func() time.Time { return time.Now().UTC() }
	service.Dispatcher = &dispatch.Dispatcher{Notifications: &notifications.Router{
		Store: hookRouting{}, Identities: hookRouting{}, MailEnabled: true, Enqueue: jobs.enqueue,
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
