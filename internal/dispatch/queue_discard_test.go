package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/memlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const rescueReason = "rescued: claim exceeded 1h0m0s"

// finalFailureSteps lists a task's dispatch.failed events, with their whole
// evidence, and its state changes, by command, in event order.
func finalFailureSteps(t *testing.T, st store.Store, ctx context.Context, taskID string) []string {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var steps []string
	for _, event := range events {
		var payload struct {
			store.DispatchFailure
			Command string `json:"command"`
		}
		if event.Kind != "dispatch.failed" && event.Kind != "task.state_changed" {
			continue
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if event.Kind == "dispatch.failed" {
			steps = append(steps, failedStep(payload.JobID, payload.Attempt, payload.Error))
			continue
		}
		steps = append(steps, payload.Command)
	}
	return steps
}

func failedStep(jobID string, attempt int, message string) string {
	return fmt.Sprintf("dispatch.failed %s attempt %d: %s", jobID, attempt, message)
}

func requireSteps(t *testing.T, st store.Store, ctx context.Context, taskID string, want ...string) {
	t.Helper()
	if got := finalFailureSteps(t, st, ctx, taskID); !slices.Equal(got, want) {
		t.Fatalf("steps=%q, want %q", got, want)
	}
}

// requireFailFinal requires a parked task whose job recorded message once,
// before stage.bounce, when the task was running, and dispatch.fail_final
// (component-durable-queue rule 9).
func requireFailFinal(t *testing.T, st store.Store, ctx context.Context, taskID, jobID, message string, wantBounce bool) {
	t.Helper()
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskParked || task.RecoveryStage != core.StageImplement {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	want := []string{failedStep(jobID, queue.DispatchTaskMaxAttempts, message)}
	if wantBounce {
		want = append(want, string(core.TaskStageBounce))
	}
	requireSteps(t, st, ctx, taskID, append(want, string(core.TaskDispatchFailFinal))...)
}

// A dispatch_task job that rescue discards reaches the final-attempt stop of
// the dispatch outcome table: a running task bounces and parks, a queued task
// parks instead of waiting to be re-enqueued with fresh attempts, and a
// repeat changes nothing (req-task-lifecycle-and-queue AC-6.2;
// component-durable-queue, Handlers).
func TestDiscardedDispatchJobParksTheTask(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		state core.TaskState
	}{{"Running", core.TaskRunning}, {"Queued", core.TaskQueued}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
			st := store.NewMemory()
			taskID := "discard-" + core.NewTaskID()
			if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", State: tc.state, NextStage: core.StageImplement, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			worker := &dispatchTaskWorker{dispatcher: New(st, &config.Config{Workspace: "test"}, nil)}
			job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
			if err := worker.Discarded(ctx, job, rescueReason); err != nil {
				t.Fatal(err)
			}
			requireFailFinal(t, st, ctx, taskID, job.ID, rescueReason, tc.state == core.TaskRunning)
			if err := worker.Discarded(ctx, job, rescueReason); err != nil {
				t.Fatalf("repeat: %v", err)
			}
			requireFailFinal(t, st, ctx, taskID, job.ID, rescueReason, tc.state == core.TaskRunning)
		})
	}
}

// A queued task whose stage a work order holds is waiting for a claimant,
// not stuck, so a discarded dispatch job leaves it alone.
func TestDiscardedDispatchJobLeavesAHeldTask(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	taskID := "discard-held-" + core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: taskID + "-implement-1", TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: taskID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	worker := &dispatchTaskWorker{dispatcher: New(st, &config.Config{Workspace: "test"}, nil)}
	if err := worker.Discarded(ctx, dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts), rescueReason); err != nil {
		t.Fatal(err)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskQueued {
		t.Fatalf("held task=%+v err=%v", task, err)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "dispatch.failed"); countErr != nil || count != 0 {
		t.Fatalf("dispatch.failed=%d err=%v", count, countErr)
	}
}

// Publication rows whose job rescue discarded become failed with the rescue
// reason, so the bounded automatic re-enqueue finds them
// (req-bounded-automatic-recovery AC-4.1).
func TestDiscardedPublicationJobsMarkTheRowFailed(t *testing.T) {
	t.Parallel()
	t.Run("Review", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
		if err := worker.Discarded(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5), rescueReason); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		if err != nil || stored.State != core.ReviewPublicationFailed || stored.LastError != rescueReason {
			t.Fatalf("publication=%+v err=%v", stored, err)
		}
		if err = worker.Discarded(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5), "again"); err != nil {
			t.Fatal(err)
		}
		if count, countErr := st.CountEvents(ctx, publication.TaskID, "review.publication_failed"); countErr != nil || count != 1 {
			t.Fatalf("review.publication_failed=%d err=%v", count, countErr)
		}
	})
	t.Run("GitHubIssue", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, taskID := githubIssuePublicationFixture(t)
		if err := worker.Discarded(ctx, githubIssuePublicationJob(taskID, 5), rescueReason); err != nil {
			t.Fatal(err)
		}
		lifecycle, _, err := st.GetGitHubLifecycle(ctx, taskID)
		if err != nil || lifecycle.State != core.GitHubPublicationFailed || lifecycle.LastError != rescueReason {
			t.Fatalf("lifecycle=%+v err=%v", lifecycle, err)
		}
		if err = worker.Discarded(ctx, githubIssuePublicationJob(taskID, 5), "again"); err != nil {
			t.Fatal(err)
		}
		if count, countErr := st.CountEvents(ctx, taskID, "github_issue.publication_failed"); countErr != nil || count != 1 {
			t.Fatalf("github_issue.publication_failed=%d err=%v", count, countErr)
		}
	})
}

// failingTaskStore fails GetTask, the early return a publication attempt
// takes after it records retrying.
type failingTaskStore struct {
	store.Store
	err error
}

func (s failingTaskStore) GetTask(context.Context, string) (core.Task, error) {
	return core.Task{}, s.err
}

// A publication attempt that returns before its forge call keeps the row
// retrying on an earlier attempt and marks it failed on the last one, for the
// review and GitHub issue workers (component-durable-queue, Handlers;
// req-bounded-automatic-recovery AC-4.1).
func TestPublicationEarlyReturnOnLastAttemptMarksFailed(t *testing.T) {
	t.Parallel()
	wantErr := errors.New("task read unavailable")
	t.Run("ReviewTaskRead", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
		worker.dispatcher.Store = failingTaskStore{Store: st, err: wantErr}
		if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)); !errors.Is(err, wantErr) {
			t.Fatalf("first attempt err=%v", err)
		}
		stored, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		if err != nil || stored.State != core.ReviewPublicationRetrying || stored.LastError != wantErr.Error() {
			t.Fatalf("after first attempt=%+v err=%v", stored, err)
		}
		if err = worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5)); !errors.Is(err, wantErr) {
			t.Fatalf("last attempt err=%v", err)
		}
		stored, err = st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		if err != nil || stored.State != core.ReviewPublicationFailed || stored.LastError != wantErr.Error() {
			t.Fatalf("after last attempt=%+v err=%v", stored, err)
		}
	})
	t.Run("ReviewRepositoryLookup", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
		worker.dispatcher = New(st, &config.Config{Workspace: "test"}, nil)
		err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5))
		if err == nil || !strings.Contains(err.Error(), "GitHub repository is not configured") {
			t.Fatalf("last attempt err=%v", err)
		}
		stored, getErr := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		if getErr != nil || stored.State != core.ReviewPublicationFailed || stored.LastError != err.Error() {
			t.Fatalf("after last attempt=%+v err=%v", stored, getErr)
		}
	})
	t.Run("GitHubIssueTaskRead", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, taskID := githubIssuePublicationFixture(t)
		worker.dispatcher.PublishIssue = func(context.Context, githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
			t.Fatal("publication reached the forge")
			return githubtrigger.IssuePublicationResult{}, nil
		}
		worker.dispatcher.Store = failingTaskStore{Store: st, err: wantErr}
		if err := worker.Work(ctx, githubIssuePublicationJob(taskID, 1)); !errors.Is(err, wantErr) {
			t.Fatalf("first attempt err=%v", err)
		}
		lifecycle, _, err := st.GetGitHubLifecycle(ctx, taskID)
		if err != nil || lifecycle.State != core.GitHubPublicationRetrying || lifecycle.LastError != wantErr.Error() {
			t.Fatalf("after first attempt=%+v err=%v", lifecycle, err)
		}
		if err = worker.Work(ctx, githubIssuePublicationJob(taskID, 5)); !errors.Is(err, wantErr) {
			t.Fatalf("last attempt err=%v", err)
		}
		lifecycle, _, err = st.GetGitHubLifecycle(ctx, taskID)
		if err != nil || lifecycle.State != core.GitHubPublicationFailed || lifecycle.LastError != wantErr.Error() {
			t.Fatalf("after last attempt=%+v err=%v", lifecycle, err)
		}
	})
}

// The daemon registers a discard handler for dispatch_task and the forge
// publication kinds, so rescue reaches their stop; other kinds keep none.
func TestRegistrationsBindDiscardHandlers(t *testing.T) {
	t.Parallel()
	d := New(store.NewMemory(), &config.Config{Workspace: "test"}, nil)
	want := map[string]bool{
		queue.DispatchTaskArgs{}.Kind():           true,
		queue.ReviewPublicationArgs{}.Kind():      true,
		queue.GitHubIssuePublicationArgs{}.Kind(): true,
		// A discarded policy status job leaves its row failed for the next
		// re-evaluation (component-git-delivery invariant 37).
		queue.ReviewPolicyStatusArgs{}.Kind(): true,
		// A discarded verification publication fails its delivery row.
		queue.VerificationPublicationArgs{}.Kind(): true,
	}
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		if got := registration.Discarded != nil; got != want[registration.Kind] {
			t.Errorf("%s discard handler bound=%t, want %t", registration.Kind, got, want[registration.Kind])
		}
	}
}

// flakyStore fails the first calls of chosen store operations, as a transient
// outage does.
type flakyStore struct {
	store.Store
	// getTaskID limits GetTask failures to one task, when set.
	getTaskID                          string
	getTask, updateReview, updateIssue atomic.Int32
	failCommand                        core.TaskCommand
	commandFailures                    atomic.Int32
	// recordFailures fails RecordDispatchFailure, and lookupFailures fails
	// GetDispatchFailure. commitFailed commits a failed command or record
	// first, as a lost reply does.
	recordFailures, lookupFailures atomic.Int32
	commitFailed                   bool
}

var errStoreOutage = errors.New("store unavailable")

func (s *flakyStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	if (s.getTaskID == "" || s.getTaskID == id) && s.getTask.Add(-1) >= 0 {
		return core.Task{}, errStoreOutage
	}
	return s.Store.GetTask(ctx, id)
}

func (s *flakyStore) UpdateReviewPublication(ctx context.Context, publication core.ReviewPublication) error {
	if s.updateReview.Add(-1) >= 0 {
		return errStoreOutage
	}
	return s.Store.UpdateReviewPublication(ctx, publication)
}

func (s *flakyStore) UpdateGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error {
	if s.updateIssue.Add(-1) >= 0 {
		return errStoreOutage
	}
	return s.Store.UpdateGitHubLifecycle(ctx, lifecycle)
}

func (s *flakyStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, cmd taskops.Command) (core.Task, error) {
	if cmd.Kind == s.failCommand && s.commandFailures.Add(-1) >= 0 {
		if s.commitFailed {
			if _, err := s.Store.ApplyTaskCommand(ctx, lease, id, cmd); err != nil {
				return core.Task{}, err
			}
		}
		return core.Task{}, errStoreOutage
	}
	return s.Store.ApplyTaskCommand(ctx, lease, id, cmd)
}

func (s *flakyStore) RecordDispatchFailure(ctx context.Context, taskID string, failure store.DispatchFailure) (store.DispatchFailure, error) {
	if s.recordFailures.Add(-1) >= 0 {
		if s.commitFailed {
			if _, err := s.Store.RecordDispatchFailure(ctx, taskID, failure); err != nil {
				return store.DispatchFailure{}, err
			}
		}
		return store.DispatchFailure{}, errStoreOutage
	}
	return s.Store.RecordDispatchFailure(ctx, taskID, failure)
}

func (s *flakyStore) GetDispatchFailure(ctx context.Context, taskID, jobID string) (store.DispatchFailure, bool, error) {
	if s.lookupFailures.Add(-1) >= 0 {
		return store.DispatchFailure{}, false, errStoreOutage
	}
	return s.Store.GetDispatchFailure(ctx, taskID, jobID)
}

// stuckJobLog holds one job claimed by a dead worker on its last attempt.
func stuckJobLog(t *testing.T, kind, key string, args any, maxAttempts int) (*logqueue.NotifyingLog, eventlog.StreamID) {
	t.Helper()
	log := logqueue.Notify(memlog.New(), changes.NewHub())
	claimedAt := time.Now().UTC().Add(-72 * time.Hour)
	if _, err := logqueue.Enqueue(context.Background(), log, "test", kind, key, args, maxAttempts, claimedAt); err != nil {
		t.Fatal(err)
	}
	stream := logqueue.StreamFor(kind, key)
	claim := fmt.Sprintf(`{"attempt":%d,"worker":"dead","claimed_at":%q}`, maxAttempts, claimedAt.Format(time.RFC3339Nano))
	if _, err := log.Append(context.Background(), "test", stream, 1, []eventlog.NewEvent{{Kind: logqueue.KindClaimed, Payload: []byte(claim), At: claimedAt}}); err != nil {
		t.Fatal(err)
	}
	return log, stream
}

// startDiscardRuntimes starts the daemon's registrations on replicas of one log.
func startDiscardRuntimes(t *testing.T, log eventlog.Store, d *Dispatcher, replicas int) {
	t.Helper()
	configs := map[string]*config.Config{"test": {Workspace: "test"}}
	for range replicas {
		rt, err := testRuntime(t, log, d, &ShutdownMarker{}, []string{"test"}, configs, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = rt.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = rt.StopAndCancel(ctx)
		})
	}
}

func waitForDiscard(t *testing.T, log eventlog.Store, stream eventlog.StreamID, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		job, err := logqueue.Load(context.Background(), log, "test", stream)
		if err != nil {
			t.Fatal(err)
		}
		if job.State == logqueue.StateDiscarded && done() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the discard was not finalized")
}

func requireNoJobNotice(t *testing.T, notices *changes.Subscription) {
	t.Helper()
	select {
	case n := <-notices.C():
		t.Fatalf("recovery depended on notice %+v", n)
	default:
	}
}

// When the first store operation of the discard handler fails, the task still
// parks while the daemon stays up, with no notice and no restart, and across
// replicas each final transition and its evidence are recorded once
// (req-task-lifecycle-and-queue AC-6.2; component-durable-queue, Handlers).
func TestDiscardedDispatchRecoversFromAStoreFailureWithoutANotice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		state    core.TaskState
		replicas int
	}{
		{"RunningOneReplica", core.TaskRunning, 1},
		{"QueuedOneReplica", core.TaskQueued, 1},
		{"RunningTwoReplicas", core.TaskRunning, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
			inner := store.NewMemory()
			taskID := "discard-recovery-" + core.NewTaskID()
			if err := inner.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", State: tc.state, NextStage: core.StageImplement, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			st := &flakyStore{Store: inner}
			st.getTask.Store(1)
			kind := queue.DispatchTaskArgs{}.Kind()
			log, stream := stuckJobLog(t, kind, taskID, queue.DispatchTaskArgs{WorkspaceID: "test", TaskID: taskID}, queue.DispatchTaskMaxAttempts)
			notices := log.Changes().Subscribe("test", changes.Job)
			defer notices.Close()
			startDiscardRuntimes(t, log, New(st, &config.Config{Workspace: "test"}, nil), tc.replicas)
			waitForDiscard(t, log, stream, func() bool {
				task, err := inner.GetTask(ctx, taskID)
				return err == nil && task.State == core.TaskParked
			})
			if st.getTask.Load() >= 0 {
				t.Fatal("the failure was not injected")
			}
			requireNoJobNotice(t, notices)
			events, err := inner.ListEvents(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			var failed, bounced, final int
			for _, event := range events {
				switch {
				case event.Kind == "dispatch.failed":
					failed++
				case event.Kind == "task.state_changed" && strings.Contains(string(event.Payload), `"command":"stage.bounce"`):
					bounced++
				case event.Kind == "task.state_changed" && strings.Contains(string(event.Payload), `"command":"dispatch.fail_final"`):
					final++
				}
			}
			wantBounces := 0
			if tc.state == core.TaskRunning {
				wantBounces = 1
			}
			if failed != 1 || bounced != wantBounces || final != 1 {
				t.Fatalf("dispatch.failed=%d stage.bounce=%d dispatch.fail_final=%d, want 1/%d/1", failed, bounced, final, wantBounces)
			}
			discards := 0
			logEvents, err := log.Read(context.Background(), "test", stream, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range logEvents {
				if event.Kind == logqueue.KindDiscarded {
					discards++
				}
			}
			if discards != 1 {
				t.Fatalf("job.discarded=%d", discards)
			}
		})
	}
}

// When a publication row's first failed-state write fails, the row still
// becomes failed with no notice and no restart, and the failure is recorded
// once, so the bounded automatic re-enqueue finds it
// (req-bounded-automatic-recovery AC-4.1).
func TestDiscardedPublicationRecoversFromAStoreFailureWithoutANotice(t *testing.T) {
	t.Parallel()
	t.Run("Review", func(t *testing.T) {
		t.Parallel()
		ctx, inner, worker, publication := reviewPublicationFixture(t, "approve")
		st := &flakyStore{Store: inner}
		st.updateReview.Store(1)
		worker.dispatcher.Store = st
		log, stream := stuckJobLog(t, queue.ReviewPublicationArgs{}.Kind(), publication.ReviewWorkOrderID, queue.ReviewPublicationArgs{WorkspaceID: "test", ReviewWorkOrderID: publication.ReviewWorkOrderID}, 5)
		notices := log.Changes().Subscribe("test", changes.Job)
		defer notices.Close()
		startDiscardRuntimes(t, log, worker.dispatcher, 1)
		// The next alarm fire may already have re-enqueued the failed row, which
		// is the recovery this leads to, so the failure event is the proof.
		waitForDiscard(t, log, stream, func() bool {
			count, err := inner.CountEvents(ctx, publication.TaskID, "review.publication_failed")
			return err == nil && count > 0
		})
		requireNoJobNotice(t, notices)
		if count, err := inner.CountEvents(ctx, publication.TaskID, "review.publication_failed"); err != nil || count != 1 {
			t.Fatalf("review.publication_failed=%d err=%v", count, err)
		}
	})
	t.Run("GitHubIssue", func(t *testing.T) {
		t.Parallel()
		ctx, inner, worker, taskID := githubIssuePublicationFixture(t)
		st := &flakyStore{Store: inner}
		st.updateIssue.Store(1)
		worker.dispatcher.Store = st
		log, stream := stuckJobLog(t, queue.GitHubIssuePublicationArgs{}.Kind(), taskID, queue.GitHubIssuePublicationArgs{WorkspaceID: "test", TaskID: taskID}, 5)
		notices := log.Changes().Subscribe("test", changes.Job)
		defer notices.Close()
		startDiscardRuntimes(t, log, worker.dispatcher, 1)
		waitForDiscard(t, log, stream, func() bool {
			count, err := inner.CountEvents(ctx, taskID, "github_issue.publication_failed")
			return err == nil && count > 0
		})
		requireNoJobNotice(t, notices)
		if count, err := inner.CountEvents(ctx, taskID, "github_issue.publication_failed"); err != nil || count != 1 {
			t.Fatalf("github_issue.publication_failed=%d err=%v", count, err)
		}
	})
}

// A retry after any failed step records the failure and applies each final
// transition once, in order, and keeps the original error when the retry has
// another reason. The retry is the discard handler or a second run of the last
// attempt, which dispatches nothing again (component-durable-queue rule 9).
func TestDispatchFinalStepsApplyOnceAcrossRetries(t *testing.T) {
	t.Parallel()
	const original, jobID = "provider refused the dispatch", "job/dispatch_task:final@1"
	failed := failedStep(jobID, queue.DispatchTaskMaxAttempts, original)
	bounce, park := string(core.TaskStageBounce), string(core.TaskDispatchFailFinal)
	discard := func(w *dispatchTaskWorker, ctx context.Context, job queue.Job) error {
		return w.Discarded(ctx, job, original)
	}
	work := func(w *dispatchTaskWorker, ctx context.Context, job queue.Job) error { return w.Work(ctx, job) }
	for _, tc := range []struct {
		name    string
		command core.TaskCommand // Empty fails the record.
		lost    bool
		first   func(*dispatchTaskWorker, context.Context, queue.Job) error
		prefix  []string
	}{
		{"DiscardBounceFails", core.TaskStageBounce, false, discard, []string{failed}},
		{"DiscardParkFails", core.TaskDispatchFailFinal, false, discard, []string{failed, bounce}},
		{"DiscardParkReplyLost", core.TaskDispatchFailFinal, true, discard, []string{failed, bounce, park}},
		{"LastAttemptRecordReplyLost", "", true, work, []string{failed}},
		{"LastAttemptBounceFails", core.TaskStageBounce, false, work, []string{failed}},
		{"LastAttemptBounceReplyLost", core.TaskStageBounce, true, work, []string{failed, bounce}},
		{"LastAttemptParkFails", core.TaskDispatchFailFinal, false, work, []string{failed, bounce}},
		{"LastAttemptParkReplyLost", core.TaskDispatchFailFinal, true, work, []string{failed, bounce, park}},
	} {
		for _, replay := range []string{"Discard", "Work"} {
			t.Run(tc.name+"Then"+replay, func(t *testing.T) {
				t.Parallel()
				ctx, inner, worker, taskID := dispatchFailureFixture(t, false)
				st := &flakyStore{Store: inner, failCommand: tc.command, commitFailed: tc.lost}
				if tc.command == "" {
					st.recordFailures.Store(1)
				} else {
					st.commandFailures.Store(1)
				}
				runs := failingDispatch(worker, st, original)
				job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
				job.ID = jobID
				if err := tc.first(worker, ctx, job); !errors.Is(err, errStoreOutage) {
					t.Fatalf("first err=%v", err)
				}
				requireSteps(t, inner, ctx, taskID, tc.prefix...)
				dispatched := runs.Load()
				if replay == "Work" {
					if err := worker.Work(ctx, job); err == nil || err.Error() != original {
						t.Fatalf("replayed attempt err=%v, want the recorded error", err)
					}
				}
				for range 2 {
					if err := worker.Discarded(ctx, job, rescueReason); err != nil {
						t.Fatal(err)
					}
				}
				if runs.Load() != dispatched {
					t.Fatalf("the replay dispatched the task again: %d runs, then %d", dispatched, runs.Load())
				}
				requireFailFinal(t, inner, ctx, taskID, job.ID, original, true)
			})
		}
	}
}

// failingDispatch makes every dispatch of the worker fail with message over st,
// and counts them.
func failingDispatch(worker *dispatchTaskWorker, st store.Store, message string) *atomic.Int32 {
	runs := &atomic.Int32{}
	worker.dispatcher.Store, worker.shutdown = st, &ShutdownMarker{}
	worker.dispatcher.ConfigProvider = func(context.Context) (*config.Config, error) {
		runs.Add(1)
		return nil, errors.New(message)
	}
	return runs
}

// When nothing recorded the failure before the store failed, the last attempt
// returns the dispatch error as its text, which the queue hands to the discard
// handler, so the first record still names the original error.
func TestDispatchFinalFailureKeepsTheDispatchErrorText(t *testing.T) {
	t.Parallel()
	ctx, inner, worker, taskID := dispatchFailureFixture(t, false)
	st := &flakyStore{Store: inner}
	st.recordFailures.Store(1)
	failingDispatch(worker, st, "provider refused the dispatch")
	job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
	err := worker.Work(ctx, job)
	if !errors.Is(err, errStoreOutage) || err.Error() != "provider refused the dispatch" {
		t.Fatalf("last attempt err=%v", err)
	}
	requireSteps(t, inner, ctx, taskID)
	if err = worker.Discarded(ctx, job, err.Error()); err != nil {
		t.Fatal(err)
	}
	requireFailFinal(t, inner, ctx, taskID, job.ID, "provider refused the dispatch", true)
}

// A last attempt that cannot read whether its failure is recorded neither
// dispatches nor moves the task, and a daemon shutdown hands the attempt back.
func TestDispatchFinalReplayStopsOnAFailedLookup(t *testing.T) {
	t.Parallel()
	ctx, inner, worker, taskID := dispatchFailureFixture(t, false)
	st := &flakyStore{Store: inner}
	st.lookupFailures.Store(1)
	runs := failingDispatch(worker, st, "unused")
	job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
	if err := worker.Work(ctx, job); !errors.Is(err, errStoreOutage) || runs.Load() != 0 {
		t.Fatalf("err=%v dispatches=%d", err, runs.Load())
	}
	worker.dispatcher.Store = cancelledLookupStore{inner}
	worker.shutdown.Mark()
	var snooze *queue.SnoozeError
	if err := worker.Work(ctx, job); !errors.As(err, &snooze) || runs.Load() != 0 {
		t.Fatalf("shutdown err=%v dispatches=%d, want a snooze", err, runs.Load())
	}
	requireSteps(t, inner, ctx, taskID)
}

type cancelledLookupStore struct{ store.Store }

func (cancelledLookupStore) GetDispatchFailure(context.Context, string, string) (store.DispatchFailure, bool, error) {
	return store.DispatchFailure{}, false, context.Canceled
}

// A task recovered after its job's last failure can exhaust the next job at the
// same attempt number. Each job records its own failure.
func TestDispatchFinalFailureIsRecordedForEachGeneration(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, false)
	exhaust := func(jobID, message string) {
		t.Helper()
		failingDispatch(worker, st, message)
		job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
		job.ID = jobID
		if err := worker.Work(ctx, job); err == nil || err.Error() != message {
			t.Fatalf("last attempt err=%v", err)
		}
		if err := worker.Discarded(ctx, job, rescueReason); err != nil {
			t.Fatal(err)
		}
	}
	exhaust("job@1", "first")
	if _, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskRecover, NextStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	exhaust("job@2", "second")
	requireSteps(t, st, ctx, taskID,
		failedStep("job@1", queue.DispatchTaskMaxAttempts, "first"), string(core.TaskStageBounce), string(core.TaskDispatchFailFinal),
		string(core.TaskRecover),
		failedStep("job@2", queue.DispatchTaskMaxAttempts, "second"), string(core.TaskDispatchFailFinal))
}

// A task another command already moved on keeps its history: the last attempt
// records no failure for it.
func TestDispatchFinalFailureLeavesAMovedTaskAlone(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, false)
	if _, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}
	wantErr := errors.New("provider refused the dispatch")
	if err := worker.handleFailure(ctx, dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts), wantErr); !errors.Is(err, wantErr) {
		t.Fatalf("err=%v", err)
	}
	requireSteps(t, st, ctx, taskID, string(core.TaskCancel))
}

// A task that no longer exists has nothing to finalize, so a retry ends.
func TestDiscardedDispatchForAMissingTaskEnds(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	worker := &dispatchTaskWorker{dispatcher: New(store.NewMemory(), &config.Config{Workspace: "test"}, nil)}
	if err := worker.Discarded(ctx, dispatchTaskJob("missing", queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts), rescueReason); err != nil {
		t.Fatal(err)
	}
}

// blockingStore blocks the first call of one operation until released, then
// honors the caller's context, as a durable store does, and memory does not.
type blockingStore struct {
	store.Store
	taskID          string
	entered         chan struct{}
	release         chan struct{}
	blockGetTask    atomic.Bool
	blockReviewPubl atomic.Bool
}

func (s *blockingStore) wait(ctx context.Context) error {
	close(s.entered)
	<-s.release
	return ctx.Err()
}

func (s *blockingStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	if id == s.taskID && s.blockGetTask.CompareAndSwap(true, false) {
		task, err := s.Store.GetTask(ctx, id)
		close(s.entered)
		<-s.release
		return task, err // The read ended before the block; the handler holds it.
	}
	return s.Store.GetTask(ctx, id)
}

func (s *blockingStore) UpdateReviewPublication(ctx context.Context, publication core.ReviewPublication) error {
	if s.blockReviewPubl.CompareAndSwap(true, false) {
		if err := s.wait(ctx); err != nil {
			return err
		}
	}
	return s.Store.UpdateReviewPublication(ctx, publication)
}

// startReplica starts one runtime on a short threshold, so its budget ends
// quickly on the real clock. Its job handlers finish at once.
func startReplica(t *testing.T, log eventlog.Store, d *Dispatcher, worker string, threshold time.Duration) *logqueue.Runtime {
	t.Helper()
	rt := logqueue.NewRuntime(log, logqueue.Options{Workspaces: []string{"test"}, RescueStuckAfter: threshold, WorkerID: worker, Logf: t.Logf})
	for _, registration := range d.Registrations(&ShutdownMarker{}) {
		registration.Handle = func(context.Context, queue.Job) error { return nil }
		rt.Register(registration)
	}
	if err := rt.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.StopAndCancel(ctx)
	})
	return rt
}

// A replica blocked in its handler past the end of its claim makes no write when
// it wakes. Another replica takes over and parks the task, an operator recovers
// it, and a newer generation runs. The stale handler then parks nothing, and one
// failure is recorded (req-task-lifecycle-and-queue AC-6.2).
func TestStaleDispatchHandlerLeavesARecoveredTaskAlone(t *testing.T) {
	t.Parallel()
	const threshold = 200 * time.Millisecond
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	inner := store.NewMemory()
	taskID := "discard-stale-" + core.NewTaskID()
	if err := inner.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	blocking := &blockingStore{Store: inner, taskID: taskID, entered: make(chan struct{}), release: make(chan struct{})}
	blocking.blockGetTask.Store(true)
	kind := queue.DispatchTaskArgs{}.Kind()
	args := queue.DispatchTaskArgs{WorkspaceID: "test", TaskID: taskID}
	log, stream := stuckJobLog(t, kind, taskID, args, queue.DispatchTaskMaxAttempts)
	startReplica(t, log, New(blocking, &config.Config{Workspace: "test"}, nil), "a", threshold)
	<-blocking.entered
	// A's budget ends while it is blocked, and B takes over.
	startReplica(t, log, New(inner, &config.Config{Workspace: "test"}, nil), "b", threshold)
	waitForDiscard(t, log, stream, func() bool {
		task, err := inner.GetTask(ctx, taskID)
		return err == nil && task.State == core.TaskParked
	})
	if _, err := taskops.New(inner).Perform(ctx, taskID, taskops.Command{Kind: core.TaskRecover, NextStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if inserted, err := logqueue.Enqueue(context.Background(), log, "test", kind, taskID, args, queue.DispatchTaskMaxAttempts, time.Now().UTC()); err != nil || !inserted {
		t.Fatalf("newer generation inserted=%t err=%v", inserted, err)
	}
	close(blocking.release)
	time.Sleep(2 * threshold)
	task, err := inner.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskQueued {
		t.Fatalf("recovered task=%+v err=%v", task, err)
	}
	if count, countErr := inner.CountEvents(ctx, taskID, "dispatch.failed"); countErr != nil || count != 1 {
		t.Fatalf("dispatch.failed=%d err=%v", count, countErr)
	}
	job, err := logqueue.Load(context.Background(), log, "test", stream)
	if err != nil || job.Generation != 2 {
		t.Fatalf("job=%+v err=%v", job, err)
	}
}

// A replica blocked inside its failed-state write past the end of its claim
// writes nothing when it wakes, so a row already retrying again in a newer
// generation keeps that state, and one failure is recorded.
func TestStalePublicationHandlerLeavesANewerGenerationAlone(t *testing.T) {
	t.Parallel()
	const threshold = 200 * time.Millisecond
	ctx, inner, worker, publication := reviewPublicationFixture(t, "approve")
	blocking := &blockingStore{Store: inner, entered: make(chan struct{}), release: make(chan struct{})}
	blocking.blockReviewPubl.Store(true)
	worker.dispatcher.Store = blocking
	kind := queue.ReviewPublicationArgs{}.Kind()
	args := queue.ReviewPublicationArgs{WorkspaceID: "test", ReviewWorkOrderID: publication.ReviewWorkOrderID}
	log, stream := stuckJobLog(t, kind, publication.ReviewWorkOrderID, args, 5)
	startReplica(t, log, worker.dispatcher, "a", threshold)
	<-blocking.entered
	startReplica(t, log, New(inner, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil), "b", threshold)
	waitForDiscard(t, log, stream, func() bool {
		count, err := inner.CountEvents(ctx, publication.TaskID, "review.publication_failed")
		return err == nil && count > 0
	})
	stored, err := inner.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if err != nil {
		t.Fatal(err)
	}
	stored.State = core.ReviewPublicationRetrying
	if err = inner.UpdateReviewPublication(ctx, stored); err != nil {
		t.Fatal(err)
	}
	close(blocking.release)
	time.Sleep(2 * threshold)
	stored, err = inner.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if err != nil || stored.State != core.ReviewPublicationRetrying {
		t.Fatalf("publication=%+v err=%v", stored, err)
	}
	if count, countErr := inner.CountEvents(ctx, publication.TaskID, "review.publication_failed"); countErr != nil || count != 1 {
		t.Fatalf("review.publication_failed=%d err=%v", count, countErr)
	}
}

// The handlers check their context before each write, because a store that
// ignores it, as memory does, would otherwise accept a write after the claim.
func TestDiscardHandlersWriteNothingAfterTheirContextEnds(t *testing.T) {
	t.Parallel()
	ended := func(parent context.Context) context.Context {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx
	}
	t.Run("Dispatch", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, taskID := dispatchFailureFixture(t, false)
		job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
		if err := worker.Discarded(ended(ctx), job, rescueReason); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if task, err := st.GetTask(ctx, taskID); err != nil || task.State != core.TaskRunning {
			t.Fatalf("task=%+v err=%v", task, err)
		}
	})
	t.Run("Review", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
		if err := worker.Discarded(ended(ctx), reviewPublicationJob(publication.ReviewWorkOrderID, 5), rescueReason); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if stored, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID); err != nil || stored.State == core.ReviewPublicationFailed {
			t.Fatalf("publication=%+v err=%v", stored, err)
		}
	})
	t.Run("GitHubIssue", func(t *testing.T) {
		t.Parallel()
		ctx, st, worker, taskID := githubIssuePublicationFixture(t)
		if err := worker.Discarded(ended(ctx), githubIssuePublicationJob(taskID, 5), rescueReason); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
		if lifecycle, _, err := st.GetGitHubLifecycle(ctx, taskID); err != nil || lifecycle.State == core.GitHubPublicationFailed {
			t.Fatalf("lifecycle=%+v err=%v", lifecycle, err)
		}
	})
}
