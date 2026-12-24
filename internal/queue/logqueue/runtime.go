package logqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
)

// PeerTailInterval is how often a daemon that runs beside other daemons on a
// backend without change notification runs its one daemon-wide peer check,
// which publishes a job notice for each workspace whose log advanced
// (DEC-99(3); feature-quiet-idle-runtime, Peers; req-quiet-idle-runtime
// AC-1.3, AC-2.5). The runtime itself keeps no peer timer.
const PeerTailInterval = 30 * time.Second

// Runtime is queue.Runtime on the event log.
//
// One goroutine per workspace catches up on the log, folding job streams
// into an in-memory index, once at start and then only when a job change
// notice wakes it, including one the daemon-wide peer check republishes; one goroutine per (workspace, kind)
// drains that index one job at a time, so a workspace never runs two jobs of
// one kind at once (DEC-99(1); component-durable-queue). A
// claim is an expected-version append, so any number of replicas may run
// the same runtime against the same log. One deadline alarm per workspace
// runs the order clock at the earliest recorded deadline and writes nothing
// to the log: a tick is not a fact, and the tick handler is idempotent under
// concurrent replicas.
type Runtime struct {
	log    eventlog.Store
	opts   Options
	hub    *changes.Hub
	mu     sync.Mutex
	regs   map[string]queue.Registration
	spaces map[string]*workspace
	// retiring holds the newest dropped entry of a workspace until its loops
	// and its last handler have ended. carried holds the discards that a
	// dropped entry left unfinished, for the entry that follows it.
	retiring map[string]*workspace
	carried  map[string]map[eventlog.StreamID]pendingDiscard
	started  bool
	// stopping refuses new workspaces once Stop waits for the loops.
	stopping bool
	// runCtx is cancelled by StopAndCancel; loopCtx by Stop.
	loopCtx    context.Context
	cancelLoop context.CancelFunc
	runCtx     context.Context
	cancelRun  context.CancelFunc
	wg         sync.WaitGroup
	clockKind  string
	// diagnostics holds the secret of key-free log labels; NewRuntime sets
	// the process-wide one.
	diagnostics *diagnosticSecrets
}

// Options configure the runtime.
type Options struct {
	Workspaces []string
	// RescueStuckAfter is how long a claimed job may run before a catch-up
	// treats its worker as dead and reschedules or discards it.
	RescueStuckAfter time.Duration
	// Changes is the hub whose job notices wake each workspace's catch-up.
	// Nil selects the hub of a log that exposes Changes(), such as a
	// backend's Log(), and otherwise a private hub.
	Changes *changes.Hub
	// Deadlines is the deadline alarm's source of stored deadlines; nil
	// means the alarm serves only the index and notices.
	Deadlines DeadlineSource
	// Admit reports whether the workspace may start work now. The runtime
	// asks it right before each claim, clock pass, and rescue, because a
	// workspace can stop while its work already waits here. Work that is
	// refused stays queued. An error refuses the work too. Nil admits all.
	Admit func(ctx context.Context, workspace string) (bool, error)
	// AdmitClock is Admit for a pass of the order clock. The context that it
	// returns carries what the pass was admitted under, and the pass runs in
	// it. Nil uses Admit.
	AdmitClock func(ctx context.Context, workspace string) (context.Context, bool, error)
	// WorkerID names this process in claims.
	WorkerID string
	// Now is the clock; tests replace it.
	Now func() time.Time
	// Logf receives operational messages; nil discards them.
	Logf func(string, ...any)
}

var _ queue.Runtime = (*Runtime)(nil)

type workspace struct {
	id       string
	position eventlog.Position
	jobs     map[eventlog.StreamID]*Job
	// running marks kinds whose worker holds a job, so the index and the
	// worker agree on "one at a time" even before the claim event is read
	// back from the log.
	running map[string]bool
	// discards holds the discard handlers this process must retry.
	discards map[eventlog.StreamID]pendingDiscard
	// wakes holds one channel per worker kind, so every worker learns of
	// every catch-up; a shared channel would let one kind take another's.
	wakes map[string]chan struct{}
	// fold asks the poll loop to catch up after this process recorded an
	// outcome, so its own completions and discards, which raise no notice,
	// reach the index.
	fold chan struct{}
	// alarmIndex tells the deadline alarm the index changed; alarmReread
	// asks it to read the stored deadline again after a local job outcome.
	alarmIndex  chan struct{}
	alarmReread chan struct{}
	alarmTarget time.Time
	// ctx ends the loops of this entry, and work ends its clock pass. Neither
	// reaches a job handler, which finishes on the process's own context.
	ctx, work          context.Context
	cancel, cancelWork context.CancelFunc
	// previous is the done channel of the entry this one follows. The loops
	// wait for it and then for start, so two entries of one workspace never
	// work at the same time.
	previous <-chan struct{}
	start    chan struct{}
	release  func()
	loops    sync.WaitGroup
	// done closes when every loop and the last handler, with its recorded
	// outcome, have ended.
	done chan struct{}
	// dropped refuses every claim that is not admitted yet.
	dropped bool
	// denied marks the kinds whose worker had a claim refused by Admit.
	denied map[string]bool
	// loaded is set once the unfinished jobs are loaded from the job index
	// and position is the head read before them; until then the poll loop
	// does not tail.
	loaded bool
}

// Default retry backoff when a registration sets none: doubling from one
// second, capped at an hour.
func defaultRetryDelay(attempt int) time.Duration {
	delay := time.Second
	for i := 1; i < attempt && delay < time.Hour; i++ {
		delay *= 2
	}
	if delay > time.Hour {
		return time.Hour
	}
	return delay
}

func NewRuntime(log eventlog.Store, opts Options) *Runtime {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.WorkerID == "" {
		opts.WorkerID = "conveyord"
	}
	hub := opts.Changes
	if hub == nil {
		if source, ok := log.(interface{ Changes() *changes.Hub }); ok {
			hub = source.Changes()
		}
	}
	if hub == nil {
		hub = changes.NewHub()
	}
	rt := &Runtime{log: log, opts: opts, hub: hub, regs: map[string]queue.Registration{}, spaces: map[string]*workspace{}, retiring: map[string]*workspace{}, carried: map[string]map[eventlog.StreamID]pendingDiscard{}, diagnostics: processDiagnosticSecrets}
	rt.clockKind = queue.OrderClockArgs{}.Kind()
	for _, id := range opts.Workspaces {
		ws := newWorkspace(id)
		ws.release()
		rt.spaces[id] = ws
	}
	return rt
}

func newWorkspace(id string) *workspace {
	ws := &workspace{id: id, jobs: map[eventlog.StreamID]*Job{}, running: map[string]bool{}, discards: map[eventlog.StreamID]pendingDiscard{}, wakes: map[string]chan struct{}{}, fold: make(chan struct{}, 1),
		alarmIndex: make(chan struct{}, 1), alarmReread: make(chan struct{}, 1), start: make(chan struct{}), done: make(chan struct{}), denied: map[string]bool{}}
	ws.release = sync.OnceFunc(func() { close(ws.start) })
	return ws
}

func (rt *Runtime) Register(registration queue.Registration) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.regs[registration.Kind] = registration
}

func (rt *Runtime) registration(kind string) (queue.Registration, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	reg, ok := rt.regs[kind]
	return reg, ok
}

// EnsureWorkspace adds a workspace; if the runtime is running, its loops
// start immediately.
func (rt *Runtime) EnsureWorkspace(id string) error {
	release, err := rt.HoldWorkspace(id)
	if err != nil {
		return err
	}
	release()
	return nil
}

// HoldWorkspace adds a workspace whose loops wait until release is called, so
// the caller can repair stored state before a worker can hide the difference.
// The loops of an entry that was dropped before finish first. A runtime that
// is stopping adds nothing.
func (rt *Runtime) HoldWorkspace(id string) (release func(), err error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopping {
		return nil, errors.New("logqueue: the runtime is stopping")
	}
	if ws, ok := rt.spaces[id]; ok {
		return ws.release, nil
	}
	ws := newWorkspace(id)
	if retiring, ok := rt.retiring[id]; ok {
		ws.previous = retiring.done
	}
	if rt.started {
		rt.startWorkspaceLocked(ws)
	}
	rt.spaces[id] = ws
	return ws.release, nil
}

// DropWorkspace stops the workspace's loops and claims no further job. A job
// whose claim is already admitted runs to its end and records its outcome, and
// every other job stays queued. It does not wait: the returned channel closes
// once nothing of the workspace runs here any more.
func (rt *Runtime) DropWorkspace(id string) <-chan struct{} {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	ws, ok := rt.spaces[id]
	if !ok {
		if retiring, ok := rt.retiring[id]; ok {
			return retiring.done
		}
		done := make(chan struct{})
		close(done)
		return done
	}
	delete(rt.spaces, id)
	ws.dropped = true
	if ws.cancel == nil {
		close(ws.done) // The runtime has not started, so nothing runs.
		return ws.done
	}
	rt.retiring[id] = ws
	ws.cancel()
	ws.cancelWork()
	return ws.done
}

// RetryDenied wakes each worker whose claim Admit refused, so its waiting job
// is tried again without a new notice.
func (rt *Runtime) RetryDenied() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, ws := range rt.spaces {
		for kind := range ws.denied {
			delete(ws.denied, kind)
			if wake, ok := ws.wakes[kind]; ok {
				signal(wake)
			}
		}
	}
}

func (rt *Runtime) Start(ctx context.Context) error {
	rt.mu.Lock()
	if rt.started {
		rt.mu.Unlock()
		return errors.New("logqueue: runtime already started")
	}
	rt.started = true
	rt.loopCtx, rt.cancelLoop = context.WithCancel(context.Background())
	rt.runCtx, rt.cancelRun = context.WithCancel(context.Background())
	for _, ws := range rt.spaces {
		rt.startWorkspaceLocked(ws)
	}
	rt.mu.Unlock()
	return nil
}

// startWorkspaceLocked starts the loops of an entry. The caller holds rt.mu,
// so the loops are counted before Stop can wait for them.
func (rt *Runtime) startWorkspaceLocked(ws *workspace) {
	ws.ctx, ws.cancel = context.WithCancel(rt.loopCtx)
	ws.work, ws.cancelWork = context.WithCancel(rt.runCtx)
	loops := []func(){func() { rt.pollLoop(ws) }, func() { rt.alarmLoop(ws) }}
	for _, kind := range rt.workerKindsLocked() {
		loops = append(loops, func() { rt.workerLoop(ws, kind) })
	}
	ws.loops.Add(len(loops))
	for _, loop := range loops {
		go func() {
			defer ws.loops.Done()
			if ws.awaitStart() {
				loop()
			}
		}()
	}
	rt.wg.Add(1)
	go rt.retire(ws)
}

// awaitStart waits until the previous entry has ended and this one is
// released. It is false when this entry ends first.
func (ws *workspace) awaitStart() bool {
	if ws.previous != nil {
		select {
		case <-ws.ctx.Done():
			return false
		case <-ws.previous:
		}
	}
	select {
	case <-ws.ctx.Done():
		return false
	case <-ws.start:
	}
	return ws.ctx.Err() == nil
}

// retire waits for the end of an entry's loops, which is also the end of its
// last handler, and keeps the discards that the entry could not finish.
func (rt *Runtime) retire(ws *workspace) {
	defer rt.wg.Done()
	ws.loops.Wait()
	if ws.previous != nil {
		<-ws.previous
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	ws.cancel()
	ws.cancelWork()
	if ws.dropped && len(ws.discards) > 0 {
		rt.carried[ws.id] = ws.discards
	}
	if rt.retiring[ws.id] == ws {
		delete(rt.retiring, ws.id)
	}
	close(ws.done)
}

// adoptDiscards takes over the discards of the entry before this one. The next
// rescue tests each one against the stream before it acts on it.
func (rt *Runtime) adoptDiscards(ws *workspace) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for stream, pending := range rt.carried[ws.id] {
		ws.discards[stream] = pending
	}
	delete(rt.carried, ws.id)
}

// workerKindsLocked are the registered kinds that run as queued jobs; the
// order clock runs on the deadline alarm. The caller holds rt.mu.
func (rt *Runtime) workerKindsLocked() []string {
	kinds := make([]string, 0, len(rt.regs))
	for kind := range rt.regs {
		if kind != rt.clockKind {
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	return kinds
}

// Stop drains: loops end, running handlers finish.
func (rt *Runtime) Stop(ctx context.Context) error {
	rt.mu.Lock()
	if !rt.started {
		rt.mu.Unlock()
		return nil
	}
	rt.stopping = true
	cancel := rt.cancelLoop
	rt.mu.Unlock()
	cancel()
	return rt.wait(ctx)
}

// StopAndCancel interrupts running handlers, then waits.
func (rt *Runtime) StopAndCancel(ctx context.Context) error {
	rt.mu.Lock()
	if !rt.started {
		rt.mu.Unlock()
		return nil
	}
	rt.stopping = true
	cancelLoop, cancelRun := rt.cancelLoop, rt.cancelRun
	rt.mu.Unlock()
	cancelLoop()
	cancelRun()
	return rt.wait(ctx)
}

func (rt *Runtime) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		rt.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pollLoop catches up once and then waits: it catches up again only on a job
// notice for the workspace (or for every workspace, after a peer listener
// reconnects), including one the daemon-wide peer check republishes, and on
// its own fold signal. It keeps no peer timer, so while idle it sends no
// statement (req-quiet-idle-runtime AC-1.1, AC-1.3, AC-2.1). Rescue runs
// after every catch-up once the job index is loaded.
func (rt *Runtime) pollLoop(ws *workspace) {
	rt.adoptDiscards(ws)
	notices := rt.hub.Subscribe(ws.id, changes.Job)
	defer notices.Close()
	// A failed catch-up, whether its index load or a later tail failed, and a
	// failed rescue, including a discard handler's failure, are retried on the
	// next wake and on their own bounded backoff, so they do not wait for an
	// unrelated notice (req-quiet-idle-runtime AC-2.1;
	// req-task-lifecycle-and-queue AC-6.2). The timer is armed only after a
	// failure and stopped by the next success, so an idle daemon sends no
	// statement (AC-1.1, AC-1.3).
	var retryDelay time.Duration
	var retryTimer *time.Timer
	defer func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}
	}()
	for {
		err := rt.catchUp(ws.ctx, ws)
		failed := err != nil && !errors.Is(err, context.Canceled)
		if failed {
			rt.opts.Logf("logqueue: workspace %s: tail: %v", ws.id, err)
		}
		loaded := rt.loaded(ws)
		if loaded {
			if err := rt.rescue(ws.ctx, ws); err != nil && !errors.Is(err, context.Canceled) {
				rt.opts.Logf("logqueue: workspace %s: rescue: %v", ws.id, err)
				failed = true
			}
		}
		var retry <-chan time.Time
		if failed || !loaded {
			retryDelay = nextLoadRetry(retryDelay)
			if retryTimer == nil {
				retryTimer = time.NewTimer(retryDelay)
			} else {
				retryTimer.Reset(retryDelay)
			}
			retry = retryTimer.C
		} else {
			retryDelay = 0
			if retryTimer != nil {
				retryTimer.Stop()
			}
		}
		select {
		case <-ws.ctx.Done():
			return
		case <-notices.C():
		case <-ws.fold:
		case <-retry:
		}
	}
}

// catchUp applies every job event after the workspace's position. The
// first catch-up loads the unfinished jobs from the job index. An event a
// job in memory already reflects, because its index row was read after
// the event committed, is skipped, so every event folds once.
func (rt *Runtime) catchUp(ctx context.Context, ws *workspace) error {
	if !rt.loaded(ws) {
		if err := rt.load(ctx, ws); err != nil {
			return fmt.Errorf("load job index: %w", err)
		}
	}
	for {
		rt.mu.Lock()
		after := ws.position
		rt.mu.Unlock()
		events, err := rt.log.Tail(ctx, ws.id, after, 1000)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		loadedStreams := map[eventlog.StreamID]*Job{}
		for _, stream := range rt.unknownStreams(ws, events) {
			job, err := rt.loadStream(ctx, ws, stream)
			if err != nil {
				return rt.protectStreamError("load", ws.id, stream, err)
			}
			loadedStreams[stream] = &job
		}
		rt.mu.Lock()
		for stream, job := range loadedStreams {
			if _, ok := ws.jobs[stream]; !ok && job.Head > 0 {
				ws.jobs[stream] = job
			}
		}
		for _, event := range events {
			ws.position = event.Position
			if event.Stream.Type() != StreamType {
				continue
			}
			job, ok := ws.jobs[event.Stream]
			if ok && event.Version <= job.Head {
				continue
			}
			if !ok {
				fresh := NewJob(ws.id, event.Stream)
				job = &fresh
				ws.jobs[event.Stream] = job
			}
			if err := job.Apply(event); err != nil {
				rt.mu.Unlock()
				// The privacy policy reads the registration, so it is
				// resolved only after the lock is released.
				return rt.protectStreamError("fold", ws.id, event.Stream, err)
			}
		}
		rt.mu.Unlock()
		rt.wakeWorkers(ws)
		signal(ws.alarmIndex)
		if len(events) < 1000 {
			return nil
		}
	}
}

func (rt *Runtime) wakeWorkers(ws *workspace) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, wake := range ws.wakes {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// wakeChannel is the worker kind's wake channel in the workspace.
func (rt *Runtime) wakeChannel(ws *workspace, kind string) chan struct{} {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	wake, ok := ws.wakes[kind]
	if !ok {
		wake = make(chan struct{}, 1)
		ws.wakes[kind] = wake
	}
	return wake
}

func (rt *Runtime) retryDelay(kind string, attempt int) time.Duration {
	if reg, ok := rt.registration(kind); ok && reg.RetryDelay != nil {
		return reg.RetryDelay(attempt)
	}
	return defaultRetryDelay(attempt)
}

func (rt *Runtime) appendOutcome(ctx context.Context, job Job, kind string, payload outcomePayload, now time.Time) error {
	var err error
	for range 8 {
		var encoded []byte
		encoded, err = json.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = rt.log.Append(ctx, job.Workspace, job.Stream, job.Head, []eventlog.NewEvent{{
			Kind: kind, ActorID: rt.opts.WorkerID, ActorRole: "system", Payload: encoded, At: now,
		}})
		if err == nil || !eventlog.IsVersionConflict(err) {
			return err
		}
		current, loadErr := Load(ctx, rt.log, job.Workspace, job.Stream)
		if loadErr != nil {
			return loadErr
		}
		if current.State != StateRunning || current.Generation != job.Generation || current.Attempt != job.Attempt {
			return err
		}
		if kind == KindCompleted && current.RerunRequested {
			kind = KindSnoozed
			payload.Until = now
		}
		job.Head = current.Head
	}
	return err
}

// workerLoop drains one kind in one workspace, one job at a time. With
// nothing claimable it waits for a wake: a catch-up's, or the deadline
// alarm's when a scheduled job falls due. It sets no timer of its own.
func (rt *Runtime) workerLoop(ws *workspace, kind string) {
	wake := rt.wakeChannel(ws, kind)
	for {
		// A refused claim waits like an empty queue. The job is still
		// claimable, so trying it again at once would never stop.
		job, ok := rt.next(ws, kind)
		if ok {
			ok = rt.run(ws, kind, job)
		}
		if ok {
			if ws.ctx.Err() != nil {
				return
			}
			continue
		}
		select {
		case <-ws.ctx.Done():
			return
		case <-wake:
		}
		if ws.ctx.Err() != nil {
			return
		}
	}
}

// admitClaim reports whether the workspace may claim a job now. The kind is
// marked before the stored state is read, so a RetryDenied during the read
// still wakes this worker.
func (rt *Runtime) admitClaim(ws *workspace, kind string) bool {
	if rt.opts.Admit != nil {
		rt.mu.Lock()
		ws.denied[kind] = true
		rt.mu.Unlock()
		open, err := rt.opts.Admit(ws.ctx, ws.id)
		if err != nil && !errors.Is(err, context.Canceled) {
			rt.opts.Logf("logqueue: workspace %s: claim check: %v", ws.id, err)
		}
		if err != nil || !open {
			return false
		}
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	delete(ws.denied, kind)
	return !ws.dropped
}

// next picks the earliest claimable job of kind, marking the kind busy.
func (rt *Runtime) next(ws *workspace, kind string) (Job, bool) {
	now := rt.opts.Now().UTC()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if ws.running[kind] {
		return Job{}, false
	}
	var best *Job
	for _, job := range ws.jobs {
		if job.Kind != kind || !job.Claimable(now) {
			continue
		}
		if best == nil || job.EnqueuedAt < best.EnqueuedAt {
			best = job
		}
	}
	if best == nil {
		return Job{}, false
	}
	ws.running[kind] = true
	ws.running[kind+"|"+string(best.Stream)] = true
	return *best, true
}

func (rt *Runtime) release(ws *workspace, kind string, stream eventlog.StreamID) {
	rt.mu.Lock()
	delete(ws.running, kind)
	delete(ws.running, kind+"|"+string(stream))
	rt.mu.Unlock()
}

// run claims a job, works it, and records the outcome. A lost claim race
// is silent: the other replica owns the job now. It is false when the
// workspace may not claim, and the job then stays as it was.
func (rt *Runtime) run(ws *workspace, kind string, job Job) bool {
	// A discard handler that failed is retried once this worker has released
	// the job, so the rescue the signal starts can see it.
	retryDiscard := false
	defer func() {
		rt.release(ws, kind, job.Stream)
		if retryDiscard {
			signal(ws.fold)
		}
	}()
	reg, ok := rt.registration(kind)
	if !ok {
		return true
	}
	if !rt.admitClaim(ws, kind) {
		return false
	}
	now := rt.opts.Now().UTC()
	attempt := job.Attempt + 1
	claim, err := json.Marshal(claimedPayload{Attempt: attempt, Worker: rt.opts.WorkerID, ClaimedAt: now})
	if err != nil {
		rt.opts.Logf("logqueue: encode claim: %v", err)
		return true
	}
	// A drop does not interrupt this append. Its answer decides whether the
	// job runs, and an interrupted append could have claimed it unseen.
	head, err := rt.log.Append(rt.loopCtx, job.Workspace, job.Stream, job.Head, []eventlog.NewEvent{{
		Kind: KindClaimed, ActorID: rt.opts.WorkerID, ActorRole: "system", Payload: claim, At: now,
	}})
	if err != nil {
		if !eventlog.IsVersionConflict(err) && !errors.Is(err, context.Canceled) {
			if rt.hidesKey(job.Stream) {
				rt.opts.Logf("logqueue: claim %s: %s", rt.logJobID(job), causeClass(err))
			} else {
				rt.opts.Logf("logqueue: claim %s: %v", job.ID(), err)
			}
		}
		rt.refresh(ws, job.Stream)
		return true
	}
	rt.mu.Lock()
	if current, ok := ws.jobs[job.Stream]; ok {
		current.State, current.Attempt, current.ClaimedAt, current.ClaimedBy, current.Head = StateRunning, attempt, now, rt.opts.WorkerID, head
	}
	rt.mu.Unlock()
	job.State, job.Attempt, job.ClaimedAt, job.ClaimedBy, job.Head = StateRunning, attempt, now, rt.opts.WorkerID, head

	handlerErr := reg.Handle(rt.runCtx, queue.Job{
		WorkspaceID: ws.id, ID: job.ID(), Kind: kind, Attempt: attempt, MaxAttempts: job.MaxAttempts, Args: job.Args,
	})
	finished := rt.opts.Now().UTC()
	var snooze *queue.SnoozeError
	outcome := outcomePayload{Attempt: attempt}
	var outcomeKind string
	switch {
	case handlerErr == nil:
		outcomeKind = KindCompleted
	case errors.As(handlerErr, &snooze):
		outcomeKind = KindSnoozed
		outcome.Until = finished.Add(snooze.Duration)
	case attempt >= job.MaxAttempts:
		if reg.Discarded != nil {
			// The handler's own failure outcome may not have persisted, so
			// its idempotent discard handler confirms the stop before the
			// job is recorded as discarded (req-task-lifecycle-and-queue
			// AC-6.2; req-bounded-automatic-recovery AC-4.1).
			if err := rt.finishDiscard(ws, reg, job, handlerErr.Error(), false); err != nil {
				rt.opts.Logf("logqueue: workspace %s: %v", ws.id, err)
				retryDiscard = true
			}
			return true
		}
		outcomeKind = KindDiscarded
		outcome.Error = handlerErr.Error()
	default:
		outcomeKind = KindFailed
		outcome.Error = handlerErr.Error()
		outcome.NextAt = finished.Add(rt.retryDelay(kind, attempt))
	}
	// The outcome is recorded even during cancellation, so a snooze from a
	// shutdown-interrupted handler lands before the process exits. The index
	// learns the outcome from the tail, never from a local apply, so every
	// event folds exactly once; until then the job reads as running, which
	// keeps the worker from re-claiming it.
	if err := rt.appendOutcome(context.Background(), job, outcomeKind, outcome, finished); err != nil {
		if rt.hidesKey(job.Stream) {
			rt.opts.Logf("logqueue: record %s for %s: %s", outcomeKind, rt.logJobID(job), causeClass(err))
		} else {
			rt.opts.Logf("logqueue: record %s for %s: %v", outcomeKind, job.ID(), err)
		}
	}
	signal(ws.fold)
	signal(ws.alarmReread)
	return true
}

// refresh replaces a job's index entry with a full fold of its stream,
// used after a lost claim race so a partial history never stands in for
// the truth.
func (rt *Runtime) refresh(ws *workspace, stream eventlog.StreamID) {
	job, err := rt.loadStream(context.Background(), ws, stream)
	if err != nil {
		if rt.hidesKey(stream) {
			rt.opts.Logf("logqueue: refresh %s: %s", rt.logStreamID(ws.id, stream), causeClass(err))
		} else {
			rt.opts.Logf("logqueue: refresh %s: %v", stream, err)
		}
		return
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if current, ok := ws.jobs[stream]; ok && current.Head > job.Head {
		return // The tail folded a later event during the read.
	}
	if job.Head > 0 {
		ws.jobs[stream] = &job
	} else {
		delete(ws.jobs, stream)
	}
}

// Snapshot returns the runtime's view of a workspace's jobs, for tests.
func (rt *Runtime) Snapshot(workspaceID string) []Job {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	ws, ok := rt.spaces[workspaceID]
	if !ok {
		return nil
	}
	out := make([]Job, 0, len(ws.jobs))
	for _, job := range ws.jobs {
		out = append(out, *job)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Stream < out[j].Stream })
	return out
}
