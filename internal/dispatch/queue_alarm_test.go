package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// The dispatcher's registrations on the memory backend, with the store as
// the deadline source, apply each recorded deadline within five seconds
// (req-quiet-idle-runtime AC-2.4; component-durable-queue, The deadline
// alarm). Every deadline is recorded while the alarm sleeps until a later
// one, an hour away, so each case also proves that an earlier deadline moves
// a sleeping alarm forward. Each test waits on task notices, never on a
// fixed sleep, and asserts 60% of the budget so a slower CI runner passes.

const deadlineBudget = 5 * time.Second

type alarmHarness struct {
	t   *testing.T
	ctx context.Context
	st  store.Backend
	hub *changes.Hub

	runtime     *logqueue.Runtime
	farDeadline time.Time
}

func newAlarmHarness(t *testing.T) *alarmHarness {
	t.Helper()
	cfg := &config.Config{
		Workspace: "test",
		Repos:     []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}},
	}
	st := store.NewVolatileBackend()
	h := &alarmHarness{t: t, ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test"), st: st, hub: st.Changes()}
	// A far deadline: the alarm sleeps until it once the runtime starts. A
	// queued order's stored queue deadline is no deadline
	// (component-work-orders invariant 5), so the far deadline is the lease
	// of a claimed order.
	far := h.order(time.Now().UTC().Add(time.Hour))
	if _, err := storetest.ClaimWorkOrder(h.ctx, st, far.ID, core.WorkOrderClaim{SessionID: "far", ClientToken: "far-token", ClaimantID: core.TaskRunClaimantID("usr-far"), OwnerUserID: "usr-far", Lease: time.Hour, ExecutionTimeout: 2 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	far = h.state(far.ID)
	d := New(st, cfg, nil)
	runtime, err := testRuntime(t, st.Log(), d, &ShutdownMarker{}, []string{"test"}, map[string]*config.Config{"test": cfg}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = runtime.StopAndCancel(ctx)
	})
	h.farDeadline = far.LeaseExpiresAt
	h.waitSleeping(runtime, h.farDeadline)
	h.runtime = runtime
	return h
}

// order creates a running task with a queued implement order whose queue
// deadline is queueDeadline.
func (h *alarmHarness) order(queueDeadline time.Time) core.WorkOrder {
	h.t.Helper()
	id := core.NewTaskID()
	now := time.Now().UTC()
	if err := h.st.CreateTask(h.ctx, core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}); err != nil {
		h.t.Fatal(err)
	}
	orderID := id + "-implement-1"
	if err := h.st.CreateJob(h.ctx, core.Job{ID: orderID, TaskID: id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		h.t.Fatal(err)
	}
	if err := storetest.CreateWorkOrder(h.ctx, h.st, core.WorkOrder{ID: orderID, TaskID: id, JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: queueDeadline, CreatedAt: now}); err != nil {
		h.t.Fatal(err)
	}
	stored, err := h.st.GetWorkOrder(h.ctx, orderID)
	if err != nil {
		h.t.Fatal(err)
	}
	return stored
}

// waitSleeping waits until the workspace's alarm, past its start fire,
// sleeps until the far deadline.
func (h *alarmHarness) waitSleeping(runtime *logqueue.Runtime, far time.Time) {
	h.t.Helper()
	deadline := time.Now().Add(deadlineBudget)
	for time.Now().Before(deadline) {
		if target, armed := runtime.AlarmTarget("test"); armed && target.Equal(far) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	target, armed := runtime.AlarmTarget("test")
	h.t.Fatalf("alarm target=%s armed=%t, want the far deadline %s", target, armed, far)
}

// applied waits on the task's notices until done reports the deadline
// applied, and returns when it saw that.
func (h *alarmHarness) applied(taskID, what string, done func() bool) time.Time {
	h.t.Helper()
	notices := h.hub.SubscribeTask("test", taskID)
	defer notices.Close()
	timeout := time.After(deadlineBudget + 2*time.Second)
	for !done() {
		select {
		case <-notices.C():
		case <-timeout:
			h.t.Fatalf("%s never applied", what)
		}
	}
	return time.Now().UTC()
}

func (h *alarmHarness) within(what string, deadline, applied time.Time) {
	h.t.Helper()
	late := applied.Sub(deadline)
	if late < 0 {
		h.t.Fatalf("%s applied %s before its deadline", what, -late)
	}
	if late > deadlineBudget*6/10 {
		h.t.Fatalf("%s applied %s after its deadline; budget %s", what, late, deadlineBudget)
	}
	h.t.Logf("%s applied %s after its deadline", what, late.Round(time.Millisecond))
}

func (h *alarmHarness) state(id string) core.WorkOrder {
	h.t.Helper()
	order, err := h.st.GetWorkOrder(h.ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return order
}

func TestDeadlineAlarmAppliesLeaseExpiry(t *testing.T) {
	h := newAlarmHarness(t)
	order := h.order(time.Now().UTC().Add(time.Hour))
	claimed, err := storetest.ClaimWorkOrder(h.ctx, h.st, order.ID, core.WorkOrderClaim{SessionID: "lease", ClientToken: "lease-token", ClaimantID: core.TaskRunClaimantID("usr-run"), OwnerUserID: "usr-run", Lease: 1500 * time.Millisecond, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	lease := h.state(claimed.ID).LeaseExpiresAt
	at := h.applied(order.TaskID, "lease expiry", func() bool { return h.state(order.ID).State != core.WorkOrderClaimed })
	h.within("lease expiry", lease, at)
}

// A queued order's stored queue deadline arms no alarm and changes nothing
// when it passes: the order waits, queued and claimable. This replaces the
// retired expectation that the alarm fired at the queue deadline and marked
// the order stale (component-work-orders invariant 5;
// req-task-lifecycle-and-queue AC-9.5).
func TestDeadlineAlarmIgnoresStoredQueueDeadline(t *testing.T) {
	h := newAlarmHarness(t)
	order := h.order(time.Now().UTC().Add(500 * time.Millisecond))
	time.Sleep(time.Until(order.QueueDeadline) + time.Second)
	if target, armed := h.runtime.AlarmTarget("test"); !armed || !target.Equal(h.farDeadline) {
		t.Fatalf("alarm target=%s armed=%t, want the far deadline %s", target, armed, h.farDeadline)
	}
	if got := h.state(order.ID); got.State != core.WorkOrderQueued || !got.Claimable || got.RedispatchCount != 0 {
		t.Fatalf("order after its stored queue deadline=%+v, want it waiting", got)
	}
	if stale, err := h.st.CountEvents(h.ctx, order.TaskID, "work_order.stale"); err != nil || stale != 0 {
		t.Fatalf("stale events=%d err=%v, want none", stale, err)
	}
}

func TestDeadlineAlarmAppliesPublicationRetry(t *testing.T) {
	h := newAlarmHarness(t)
	window := config.DefaultRecoveryPolicy().Window
	taskID := core.NewTaskID()
	if err := h.st.CreateTask(h.ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	reviewID := taskID + "-review"
	if err := h.st.CreateJob(h.ctx, core.Job{ID: reviewID, TaskID: taskID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := h.st.QueueReviewPublication(h.ctx, core.ReviewPublication{ReviewWorkOrderID: reviewID, TaskID: taskID, JobID: reviewID, Verdict: "changes_requested", Feedback: "keep", ReviewedCommitSHA: "0123456789abcdef0123456789abcdef01234567"}); err != nil {
		t.Fatal(err)
	}
	publication, err := h.st.GetReviewPublication(h.ctx, reviewID)
	if err != nil {
		t.Fatal(err)
	}
	// The row failed again after an automatic re-enqueue one window ago, so
	// its next re-enqueue is due shortly.
	due := time.Now().UTC().Add(1500 * time.Millisecond)
	publication.State, publication.LastError, publication.ForgeErrorCategory = core.ReviewPublicationFailed, "review publish failed", "forge_request"
	publication.AutomaticReenqueueAt = due.Add(-window)
	if err := h.st.UpdateReviewPublication(h.ctx, publication); err != nil {
		t.Fatal(err)
	}
	if next, ok, err := h.st.NextDeadline(h.ctx, time.Now().UTC()); err != nil || !ok || !next.Equal(due) {
		t.Fatalf("NextDeadline=%s ok=%t err=%v, want the re-enqueue %s", next, ok, err, due)
	}
	at := h.applied(taskID, "publication retry", func() bool {
		current, err := h.st.GetReviewPublication(h.ctx, reviewID)
		return err == nil && current.State == core.ReviewPublicationRetrying
	})
	h.within("publication retry", due, at)
}

// housekeepingStore records the order clock handler's verification passes.
type housekeepingStore struct {
	store.Backend
	claimErr, expiryErr error
	expired             int
	claimActor          store.Actor
	expiryActor         store.Actor
	expiryLimit         int
	expiryBudget        time.Duration
	uploads             func(context.Context, int) (int, error)
	uploadErr           error
	uploadActor         store.Actor
	uploadLimit         int
	uploadBudget        time.Duration
	calls               []string
}

func (s *housekeepingStore) ReconcileVerificationClaims(ctx context.Context) (int, error) {
	s.calls = append(s.calls, "claims")
	s.claimActor = store.ActorFromContext(ctx)
	return 0, s.claimErr
}

func (s *housekeepingStore) ExpireVerificationChunks(ctx context.Context, limit int) (int, error) {
	s.calls = append(s.calls, "chunks")
	s.expiryActor, s.expiryLimit = store.ActorFromContext(ctx), limit
	if deadline, ok := ctx.Deadline(); ok {
		s.expiryBudget = time.Until(deadline)
	}
	return s.expired, s.expiryErr
}

func (s *housekeepingStore) ExpireImplementerUploads(ctx context.Context, limit int) (int, error) {
	s.calls = append(s.calls, "uploads")
	s.uploadActor, s.uploadLimit = store.ActorFromContext(ctx), limit
	if deadline, ok := ctx.Deadline(); ok {
		s.uploadBudget = time.Until(deadline)
	}
	if s.uploads == nil {
		return 0, s.uploadErr
	}
	return s.uploads(ctx, limit)
}

// TestOrderClockExpiresImplementerUploads: the order clock handler deletes the
// evidence staging of a released implement claim and keeps the finished file.
// It runs under its own actor and bounds, also when the verification passes
// fail. An error reaches the alarm, which retries, and a full page publishes a
// deadline notice so the next fire drains the next page (component-artifacts;
// component-durable-queue).
func TestOrderClockExpiresImplementerUploads(t *testing.T) {
	backend := store.NewVolatileBackend()
	st := &housekeepingStore{Backend: backend, claimErr: errors.New("claims unavailable"), uploads: backend.ExpireImplementerUploads}
	clock := &orderClockWorker{dispatcher: New(st, &config.Config{Workspace: "test"}, nil)}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	taskID := core.NewTaskID()
	jobID := taskID + "-implement-1"
	for _, err := range []error{
		st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: time.Now().UTC()}),
		st.CreateJob(ctx, core.Job{ID: jobID, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}),
		storetest.CreateWorkOrder(ctx, st, core.WorkOrder{ID: jobID, TaskID: taskID, JobID: jobID, Stage: core.StageImplement}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	claimed, err := storetest.ClaimWorkOrder(ctx, st, jobID, core.WorkOrderClaim{SessionID: "uploads", ClientToken: "uploads-token", ClaimantID: core.TaskRunClaimantID("usr-run"), OwnerUserID: "usr-run", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	bound := store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: jobID, SessionID: "uploads", ClaimantID: claimed.ClaimantID})
	final := testimage.PNG("order clock final")
	sum := sha256.Sum256(final)
	call := func(uploadID string, chunk *store.ImplementerEvidenceChunk, finalize *store.ImplementerEvidenceFinalize) {
		t.Helper()
		if _, err := st.WriteImplementerEvidence(bound, store.ImplementerEvidenceRequest{TaskID: taskID, JobID: jobID, WorkOrderID: jobID, AttemptID: claimed.AttemptID, UploadID: uploadID, Chunk: chunk, Finalize: finalize}); err != nil {
			t.Fatal(err)
		}
	}
	call("final", &store.ImplementerEvidenceChunk{Content: final, ContentType: "image/png"}, nil)
	call("final", nil, &store.ImplementerEvidenceFinalize{Name: "final.png", ContentType: "image/png", SizeBytes: int64(len(final)), SHA256: hex.EncodeToString(sum[:])})
	call("unfinished", &store.ImplementerEvidenceChunk{Content: []byte("partial"), ContentType: "image/png"}, nil)
	staged := func() bool {
		t.Helper()
		// An ended claim records no lease, so only staging has a deadline.
		_, ok, err := st.NextDeadline(ctx, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if _, err = storetest.ReleaseWorkerClaim(ctx, st, jobID, "", core.WorkOrderRelease{SessionID: "uploads", Reason: "stopped", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}); err != nil {
		t.Fatal(err)
	}
	if !staged() {
		t.Fatal("the released claim has no staging to delete")
	}
	attempt := int64(0)
	fire := func() error {
		attempt++
		return clock.Work(t.Context(), testJob(queue.OrderClockArgs{WorkspaceID: "test"}, attempt, 1, 1))
	}
	if err = fire(); err == nil || !strings.Contains(err.Error(), "claims unavailable") {
		t.Fatalf("handler err=%v, want the verification error beside the cleanup", err)
	}
	if left, err := backend.ExpireImplementerUploads(store.WithActor(ctx, store.SystemActor(store.ImplementerUploadCleanupActor)), 0); err != nil || left != 0 {
		t.Fatalf("staging of %d claim(s) stayed after the order clock, err=%v", left, err)
	}
	if _, content, err := st.GetArtifact(ctx, hex.EncodeToString(sum[:])); err != nil || !bytes.Equal(content, final) {
		t.Fatalf("finished file after the cleanup: %d bytes err=%v", len(content), err)
	}
	if st.uploadActor != store.SystemActor(store.ImplementerUploadCleanupActor) || st.uploadLimit != store.ImplementerUploadExpiryLimit || st.uploadBudget <= 0 || st.uploadBudget > store.ImplementerUploadExpiryBudget {
		t.Fatalf("cleanup actor=%+v limit=%d budget=%s", st.uploadActor, st.uploadLimit, st.uploadBudget)
	}

	// A failed cleanup fails the fire.
	st.claimErr, st.uploads, st.uploadErr = nil, nil, errors.New("uploads unavailable")
	if err = fire(); err == nil || !strings.Contains(err.Error(), "uploads unavailable") {
		t.Fatalf("handler err=%v, want the cleanup error", err)
	}
	// Only a full page asks for another fire.
	notices := backend.Changes().Subscribe("test", changes.Deadline)
	defer notices.Close()
	for _, page := range []struct {
		handled int
		notice  bool
	}{{store.ImplementerUploadExpiryLimit, true}, {store.ImplementerUploadExpiryLimit - 1, false}} {
		st.uploads = func(context.Context, int) (int, error) { return page.handled, nil }
		if err = fire(); err != nil {
			t.Fatal(err)
		}
		select {
		case n := <-notices.C():
			if !page.notice || n.Workspace != "test" || n.At.IsZero() {
				t.Fatalf("%d handled claims published %+v", page.handled, n)
			}
		default:
			if page.notice {
				t.Fatalf("a full page of %d claims published no deadline notice", page.handled)
			}
		}
	}
}

// TestOrderClockReconcilesVerificationClaimsAndExpiresChunks: the order clock
// handler runs claim-loss reconciliation, then chunk expiry, under the
// verification-reconciler actor with the 100-row limit and a five-second
// deadline; a claim error does not skip expiry; and a full page publishes a
// deadline notice so the next fire drains the next page
// (component-durable-queue, The deadline alarm).
func TestOrderClockReconcilesVerificationClaimsAndExpiresChunks(t *testing.T) {
	backend := store.NewVolatileBackend()
	st := &housekeepingStore{Backend: backend, claimErr: errors.New("claims unavailable"), expired: store.VerificationChunkExpiryLimit}
	notices := backend.Changes().Subscribe("test", changes.Deadline)
	defer notices.Close()
	clock := &orderClockWorker{dispatcher: New(st, &config.Config{Workspace: "test"}, nil)}
	err := clock.Work(t.Context(), testJob(queue.OrderClockArgs{WorkspaceID: "test"}, 1, 1, 1))
	if err == nil || !strings.Contains(err.Error(), "claims unavailable") {
		t.Fatalf("handler err=%v, want the claim error", err)
	}
	if strings.Join(st.calls, ",") != "claims,chunks,uploads" {
		t.Fatalf("calls=%v", st.calls)
	}
	reconciler := store.SystemActor("verification-reconciler")
	if st.claimActor != reconciler || st.expiryActor != reconciler {
		t.Fatalf("actors claims=%+v chunks=%+v", st.claimActor, st.expiryActor)
	}
	if st.expiryLimit != store.VerificationChunkExpiryLimit || st.expiryBudget <= 0 || st.expiryBudget > store.VerificationChunkExpiryBudget {
		t.Fatalf("limit=%d budget=%s", st.expiryLimit, st.expiryBudget)
	}
	select {
	case n := <-notices.C():
		if n.Workspace != "test" || n.At.IsZero() {
			t.Fatalf("full page notice=%+v", n)
		}
	default:
		t.Fatal("a full expiry page published no deadline notice")
	}

	st.claimErr, st.expired, st.calls = nil, store.VerificationChunkExpiryLimit-1, nil
	if err := clock.Work(t.Context(), testJob(queue.OrderClockArgs{WorkspaceID: "test"}, 2, 1, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-notices.C():
		t.Fatalf("a partial page published %+v", n)
	default:
	}
}
