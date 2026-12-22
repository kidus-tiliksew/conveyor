// Package dispatchfailurefixture drives the real dispatch handler through the
// queue runtime on a durable backend and pins what a dispatch job's last failed
// attempt records: dispatch.failed once for the job, then stage.bounce for a
// running task, then dispatch.fail_final, across retries of every step
// (component-durable-queue rule 9).
package dispatchfailurefixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Registrations returns the dispatcher's real queue registrations over st,
// with cfg as the dispatcher's configuration source. The fixture cannot import
// the dispatch package, whose own tests run it.
type Registrations func(st store.Store, cfg func(context.Context) (*config.Config, error)) []queue.Registration

// step is one store write of the final failure.
type step string

const (
	record step = "dispatch.failed"
	bounce step = step(core.TaskStageBounce)
	park   step = step(core.TaskDispatchFailFinal)
)

var errOutage = errors.New("store unavailable")

// Run executes every case, each in its own workspace of st.
func Run(t *testing.T, st store.Backend, registrations Registrations) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		state core.TaskState
		// fail is the step that fails once. committed fails it after its
		// commit, as a lost reply does.
		fail      step
		committed bool
		// atFault holds the steps recorded when the fault returns.
		atFault []step
		want    []step
	}{
		{name: "Queued", state: core.TaskQueued, want: []step{record, park}},
		{name: "Running", state: core.TaskRunning, want: []step{record, bounce, park}},
		{name: "RecordRollsBack", state: core.TaskRunning, fail: record, atFault: nil, want: []step{record, bounce, park}},
		{name: "RecordReplyLost", state: core.TaskQueued, fail: record, committed: true, atFault: []step{record}, want: []step{record, park}},
		{name: "BounceFails", state: core.TaskRunning, fail: bounce, atFault: []step{record}, want: []step{record, bounce, park}},
		{name: "BounceReplyLost", state: core.TaskRunning, fail: bounce, committed: true, atFault: []step{record, bounce}, want: []step{record, bounce, park}},
		{name: "ParkRollsBack", state: core.TaskQueued, fail: park, atFault: []step{record}, want: []step{record, park}},
		{name: "ParkReplyLost", state: core.TaskRunning, fail: park, committed: true, atFault: []step{record, bounce, park}, want: []step{record, bounce, park}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, st, registrations, tc.state)
			h.faults.arm(tc.fail, tc.committed, 1)
			h.exhaust(t, "provider refused the dispatch")
			h.runToDiscard(t, 1)
			if tc.fail != "" {
				if seen := h.faults.seen(); len(seen) != 1 || !slices.Equal(seen[0], tc.atFault) {
					t.Fatalf("steps at the fault=%v, want one fault at %v", seen, tc.atFault)
				}
			}
			h.requireSteps(t, expected(tc.want, h.failure(1, "provider refused the dispatch")))
			h.requireParked(t)
		})
	}
	t.Run("DiscardWithAnotherReasonAfterWork", func(t *testing.T) { runOtherReason(t, st, registrations) })
	t.Run("NewGenerationRecordsItsOwnFailure", func(t *testing.T) { runGenerations(t, st, registrations) })
	t.Run("RunningRecovery", func(t *testing.T) { runRecovery(t, st, registrations) })
}

// runOtherReason stops the process whose last attempt recorded the failure and
// could not park the task. A second process rescues the job with its own
// reason, and the recorded error stays the dispatch error.
func runOtherReason(t *testing.T, st store.Backend, registrations Registrations) {
	h := newHarness(t, st, registrations, core.TaskRunning)
	h.faults.arm(park, false, 1000)
	h.exhaust(t, "provider refused the dispatch")
	stop := h.start(t, time.Now)
	h.wait(t, "the last attempt to fail its park", func() bool { return len(h.faults.seen()) > 0 })
	stop()
	want := h.failure(1, "provider refused the dispatch")
	h.requireSteps(t, expected([]step{record, bounce}, want))
	h.faults.arm("", false, 0)
	h.clearCalls()
	// The second process's clock is past the rescue threshold.
	stop = h.start(t, pastRescue)
	h.waitDiscarded(t, 1)
	stop()
	if reasons := h.reasonList(); len(reasons) == 0 || !strings.HasPrefix(reasons[0], "rescued:") {
		t.Fatalf("discard reasons=%q, want the rescue's own reason", reasons)
	}
	h.requireSteps(t, expected([]step{record, bounce, park}, want))
	h.requireParked(t)
}

// runGenerations exhausts one job, recovers the task, and exhausts the job the
// recovery enqueued at the same attempt number.
func runGenerations(t *testing.T, st store.Backend, registrations Registrations) {
	h := newHarness(t, st, registrations, core.TaskQueued)
	h.exhaust(t, "first generation failed")
	h.runToDiscard(t, 1)
	if _, err := taskops.New(st).Perform(h.ctx, h.taskID, taskops.Command{Kind: core.TaskRecover, NextStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatalf("recover: %v", err)
	}
	h.exhaust(t, "second generation failed")
	h.runToDiscard(t, 2)
	want := expected([]step{record, park}, h.failure(1, "first generation failed"))
	want = append(want, string(core.TaskRecover))
	want = append(want, expected([]step{record, park}, h.failure(2, "second generation failed"))...)
	h.requireSteps(t, want)
	h.requireParked(t)
}

// runRecovery recovers a running task after its final failure. The recovery
// alone opens the job's next generation, a worker attempts that one, and the
// earlier generation neither runs nor parks the task again.
func runRecovery(t *testing.T, st store.Backend, registrations Registrations) {
	h := newHarness(t, st, registrations, core.TaskRunning)
	h.exhaust(t, "first generation failed")
	h.runToDiscard(t, 1)
	h.requireParked(t)
	discarded := h.job(t).Head
	if _, err := taskops.New(st).Perform(h.ctx, h.taskID, taskops.Command{Kind: core.TaskRecover, NextStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if job := h.job(t); job.Generation != 2 || job.Attempt != 0 || job.State != logqueue.StateAvailable {
		t.Fatalf("job after the recovery: state=%s generation=%d attempt=%d, want available, 2 and 0", job.State, job.Generation, job.Attempt)
	}
	h.clearCalls()
	h.failWith("second generation failed")
	// A clock that stands still keeps the first attempt's retry from falling due.
	now := time.Now()
	stop := h.start(t, func() time.Time { return now })
	h.wait(t, "the recovered job's first attempt", func() bool { return h.job(t).State == logqueue.StateScheduled })
	stop()
	if got, want := h.attemptList(), []string{h.failure(2, "").JobID + " attempt=1"}; !slices.Equal(got, want) {
		t.Fatalf("handler calls after the recovery=%q, want %q", got, want)
	}
	if reasons := h.reasonList(); len(reasons) != 0 {
		t.Fatalf("discard handler calls after the recovery=%q, want none", reasons)
	}
	events, err := st.Log().Read(h.ctx, h.workspace, h.job(t).Stream, discarded, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	// The one claim is the new generation's. Its failed attempt returns the task
	// to the queue, which asks the running job for a rerun.
	if want := []string{logqueue.KindEnqueued, logqueue.KindClaimed, logqueue.KindRerunRequested, logqueue.KindFailed}; !slices.Equal(kinds, want) {
		t.Fatalf("job events after the discard=%q, want %q", kinds, want)
	}
	retried := h.failure(2, "second generation failed")
	retried.JobID, retried.Attempt = "", 1 // A failure that is not final names no job.
	want := expected([]step{record, bounce, park}, h.failure(1, "first generation failed"))
	h.requireSteps(t, append(want, string(core.TaskRecover), failureStep(retried), string(core.TaskDispatchFailRetry)))
	if h.parked(t) {
		t.Fatal("the recovered task parked again")
	}
}

// RunRepair pins start-up repair of a running task whose dispatch job was
// discarded after its last attempt: one dispatch.failed for the job, before
// the dispatch.fail_final state change, however often repair runs. recorded, if
// set, checks the backend's own record of the job's failure event after each
// repair and after a direct record.
func RunRepair(t *testing.T, st store.Backend, recorded func(t *testing.T, ctx context.Context, taskID, jobID string)) {
	t.Helper()
	const repairReason = "the queue discarded the dispatch job after its final attempt"
	for _, tc := range []struct {
		name string
		// prior is the error the handler recorded before the process died.
		prior, want string
	}{
		{name: "NoFailureRecorded", want: repairReason},
		{name: "FailureRecordedByTheHandler", prior: "provider refused the dispatch", want: "provider refused the dispatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, st, nil, core.TaskRunning)
			if _, err := logqueue.Enqueue(h.ctx, st.Log(), h.workspace, h.args().Kind(), h.taskID, h.args(), queue.DispatchTaskMaxAttempts, time.Now().UTC()); err != nil {
				t.Fatalf("enqueue: %v", err)
			}
			seedAttempts(t, h.ctx, st, h.workspace, h.job(t), queue.DispatchTaskMaxAttempts, true)
			check := func() {
				t.Helper()
				if recorded != nil {
					recorded(t, h.ctx, h.taskID, h.job(t).ID())
				}
			}
			want := h.failure(1, tc.want)
			if tc.prior != "" {
				if _, err := st.RecordDispatchFailure(h.ctx, h.taskID, h.failure(1, tc.prior)); err != nil {
					t.Fatalf("record failure: %v", err)
				}
				check()
			}
			for range 2 {
				if _, err := st.ReconcileQueuedTasks(h.ctx); err != nil {
					t.Fatalf("repair: %v", err)
				}
				h.requireSteps(t, expected([]step{record, park}, want))
				h.requireParked(t)
				check()
			}
		})
	}
}

type harness struct {
	ctx           context.Context
	st            store.Backend
	registrations Registrations
	workspace     string
	taskID        string
	faults        *faultStore

	mu       sync.Mutex
	dispatch string
	reasons  []string
	attempts []string
}

func newHarness(t *testing.T, st store.Backend, registrations Registrations, state core.TaskState) *harness {
	t.Helper()
	suffix := core.NewTaskID()
	workspace := "dispatchfailure-" + suffix
	cfg := &config.Config{
		Workspace: workspace,
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
		Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo.git", GitHub: "acme/repo", Base: "main"}},
	}
	human := store.WithActor(t.Context(), store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err := st.CreateWorkspace(human, workspace, "Dispatch failure "+suffix, cfg); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	h := &harness{
		ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace), st: st,
		registrations: registrations, workspace: workspace, taskID: "dispatchfailure-" + suffix,
	}
	h.faults = &faultStore{Store: st, steps: h.stepNames}
	if err := st.CreateTask(h.ctx, core.Task{
		ID: h.taskID, Workspace: workspace, Repo: "repo", Title: "Final dispatch failure", BaseBranch: "main",
		Branch: "conveyor/" + h.taskID, State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return h
}

func (h *harness) args() queue.DispatchTaskArgs {
	return queue.DispatchTaskArgs{WorkspaceID: h.workspace, TaskID: h.taskID}
}

func (h *harness) job(t *testing.T) logqueue.Job {
	t.Helper()
	job, err := logqueue.Load(h.ctx, h.st.Log(), h.workspace, logqueue.StreamFor(h.args().Kind(), h.taskID))
	if err != nil {
		t.Fatalf("load job: %v", err)
	}
	return job
}

// exhaust seeds failed claims up to the attempt before the last, so the next
// claim is the last attempt, and sets the error that attempt meets.
func (h *harness) exhaust(t *testing.T, dispatchError string) {
	t.Helper()
	h.failWith(dispatchError)
	now := time.Now().UTC()
	if _, err := logqueue.Enqueue(h.ctx, h.st.Log(), h.workspace, h.args().Kind(), h.taskID, h.args(), queue.DispatchTaskMaxAttempts, now); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	seedAttempts(t, h.ctx, h.st, h.workspace, h.job(t), queue.DispatchTaskMaxAttempts-1, false)
}

// failWith sets the error that every dispatch meets.
func (h *harness) failWith(dispatchError string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dispatch = dispatchError
}

// start runs one process's queue runtime over the task's workspace.
func (h *harness) start(t *testing.T, now func() time.Time) func() {
	t.Helper()
	runtime := logqueue.NewRuntime(h.st.Log(), logqueue.Options{
		Workspaces: []string{h.workspace}, RescueStuckAfter: time.Hour, WorkerID: "fixture-" + core.NewTaskID(), Now: now, Logf: func(string, ...any) {},
	})
	for _, registration := range h.registrations(h.faults, func(context.Context) (*config.Config, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return nil, errors.New(h.dispatch)
	}) {
		if registration.Kind == h.args().Kind() {
			handle, discarded := registration.Handle, registration.Discarded
			registration.Handle = func(ctx context.Context, job queue.Job) error {
				h.mu.Lock()
				h.attempts = append(h.attempts, fmt.Sprintf("%s attempt=%d", job.ID, job.Attempt))
				h.mu.Unlock()
				return handle(ctx, job)
			}
			registration.Discarded = func(ctx context.Context, job queue.Job, reason string) error {
				h.mu.Lock()
				h.reasons = append(h.reasons, reason)
				h.mu.Unlock()
				return discarded(ctx, job, reason)
			}
		}
		runtime.Register(registration)
	}
	if err := runtime.Start(store.WithActor(context.Background(), store.SystemActor())); err != nil {
		t.Fatalf("start runtime: %v", err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := runtime.StopAndCancel(ctx); err != nil {
				t.Errorf("stop runtime: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// pastRescue is the clock of a process that starts after the rescue threshold
// of every claim the fixture makes.
func pastRescue() time.Time { return time.Now().Add(3 * time.Hour) }

// runToDiscard runs one process until it discards the job, well inside the
// rescue threshold. A committed stage.bounce asks the running job for a rerun,
// which moves the stream past this process's own claim and leaves the job its own.
func (h *harness) runToDiscard(t *testing.T, generation int) {
	t.Helper()
	stop := h.start(t, time.Now)
	h.waitDiscarded(t, generation)
	stop()
}

func (h *harness) parked(t *testing.T) bool {
	t.Helper()
	task, err := h.st.GetTask(h.ctx, h.taskID)
	if err != nil {
		t.Fatal(err)
	}
	return task.State == core.TaskParked
}

func (h *harness) reasonList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reasons)
}

func (h *harness) attemptList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.attempts)
}

func (h *harness) clearCalls() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reasons, h.attempts = nil, nil
}

func (h *harness) wait(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			job := h.job(t)
			t.Fatalf("timed out waiting for %s: job state=%s generation=%d attempt=%d", what, job.State, job.Generation, job.Attempt)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (h *harness) waitDiscarded(t *testing.T, generation int) {
	t.Helper()
	h.wait(t, "the job's discard", func() bool { return h.job(t).State == logqueue.StateDiscarded })
	if job := h.job(t); job.Generation != generation {
		t.Fatalf("job generation=%d, want %d", job.Generation, generation)
	}
}

// failure is the evidence of the generation's last attempt.
func (h *harness) failure(generation int, message string) store.DispatchFailure {
	return store.DispatchFailure{
		JobID:   fmt.Sprintf("%s@%d", logqueue.StreamFor(h.args().Kind(), h.taskID), generation),
		Attempt: queue.DispatchTaskMaxAttempts, MaxAttempts: queue.DispatchTaskMaxAttempts, Error: message,
	}
}

func (h *harness) stepNames(ctx context.Context) ([]step, error) {
	recorded, err := recordedSteps(ctx, h.st, h.taskID)
	if err != nil {
		return nil, err
	}
	var steps []step
	for _, line := range recorded {
		name, _, _ := strings.Cut(line, " ")
		steps = append(steps, step(name))
	}
	return steps, nil
}

func (h *harness) requireSteps(t *testing.T, want []string) {
	t.Helper()
	got, err := recordedSteps(h.ctx, h.st, h.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded steps:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (h *harness) requireParked(t *testing.T) {
	t.Helper()
	task, err := h.st.GetTask(h.ctx, h.taskID)
	if err != nil || task.State != core.TaskParked || task.RecoveryStage != core.StageImplement {
		t.Fatalf("task state=%s recovery stage=%s err=%v, want parked at implement", task.State, task.RecoveryStage, err)
	}
}

// expected renders the steps as recordedSteps does.
func expected(steps []step, failure store.DispatchFailure) []string {
	var out []string
	for _, s := range steps {
		if s == record {
			out = append(out, failureStep(failure))
			continue
		}
		out = append(out, string(s))
	}
	return out
}

// failureStep is how recordedSteps shows a dispatch.failed event.
func failureStep(f store.DispatchFailure) string {
	return fmt.Sprintf("%s job=%s attempt=%d/%d error=%s", record, f.JobID, f.Attempt, f.MaxAttempts, f.Error)
}

// recordedSteps lists the task's dispatch.failed events and state changes in event
// order: a failure with its whole evidence, a state change by its command.
func recordedSteps(ctx context.Context, st store.Store, taskID string) ([]string, error) {
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	var steps []string
	for _, event := range events {
		switch event.Kind {
		case store.DispatchFailedEventKind:
			var failure store.DispatchFailure
			if err := json.Unmarshal(event.Payload, &failure); err != nil {
				return nil, err
			}
			steps = append(steps, failureStep(failure))
		case "task.state_changed":
			var change struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(event.Payload, &change); err != nil {
				return nil, err
			}
			steps = append(steps, change.Command)
		}
	}
	return steps, nil
}

// seedAttempts appends attempts failed claims to an enqueued job's stream. With
// discard, the last one ends in job.discarded instead of a scheduled retry.
func seedAttempts(t *testing.T, ctx context.Context, st store.Backend, workspace string, job logqueue.Job, attempts int, discard bool) {
	t.Helper()
	at := time.Now().UTC().Add(-time.Minute)
	var events []eventlog.NewEvent
	add := func(kind string, payload map[string]any) {
		events = append(events, eventlog.NewEvent{Kind: kind, ActorID: "seed", ActorRole: "system", Payload: core.JSONPayload(payload), At: at})
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		add(logqueue.KindClaimed, map[string]any{"attempt": attempt, "worker": "seed", "claimed_at": at})
		if discard && attempt == attempts {
			add(logqueue.KindDiscarded, map[string]any{"attempt": attempt, "error": "seeded"})
			continue
		}
		add(logqueue.KindFailed, map[string]any{"attempt": attempt, "error": "seeded", "next_at": at})
	}
	if _, err := st.Log().Append(ctx, workspace, job.Stream, job.Head, events); err != nil {
		t.Fatalf("seed attempts: %v", err)
	}
}

// faultStore fails chosen final-failure writes and notes the steps that were
// recorded when each fault returned.
type faultStore struct {
	store.Store
	steps func(context.Context) ([]step, error)

	mu        sync.Mutex
	fail      step
	committed bool
	remaining int
	prefixes  [][]step
}

func (s *faultStore) arm(fail step, committed bool, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail, s.committed, s.remaining = fail, committed, times
}

func (s *faultStore) seen() [][]step {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.prefixes)
}

// take reports whether the write of name fails now, and whether it commits.
func (s *faultStore) take(name step) (fails, committed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != name || s.remaining <= 0 {
		return false, false
	}
	s.remaining--
	return true, s.committed
}

func (s *faultStore) fault(ctx context.Context) error {
	recorded, err := s.steps(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prefixes = append(s.prefixes, recorded)
	return errOutage
}

func (s *faultStore) RecordDispatchFailure(ctx context.Context, taskID string, failure store.DispatchFailure) (store.DispatchFailure, error) {
	fails, committed := s.take(record)
	if !fails {
		return s.Store.RecordDispatchFailure(ctx, taskID, failure)
	}
	if committed {
		if _, err := s.Store.RecordDispatchFailure(ctx, taskID, failure); err != nil {
			return store.DispatchFailure{}, err
		}
	}
	return store.DispatchFailure{}, s.fault(ctx)
}

func (s *faultStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	fails, committed := s.take(step(command.Kind))
	if !fails {
		return s.Store.ApplyTaskCommand(ctx, lease, id, command)
	}
	if committed {
		if _, err := s.Store.ApplyTaskCommand(ctx, lease, id, command); err != nil {
			return core.Task{}, err
		}
	}
	return core.Task{}, s.fault(ctx)
}
