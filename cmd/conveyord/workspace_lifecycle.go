package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// workspaceRuntime is the part of the queue runtime that starts and stops the
// loops of one workspace.
type workspaceRuntime interface {
	HoldWorkspace(id string) (release func(), err error)
	DropWorkspace(id string) <-chan struct{}
	RetryDenied()
}

// workspaceFallback is the part of the timed GitHub fallback that starts and
// stops the worker of one workspace.
type workspaceFallback interface {
	Add(id string)
	Drop(id string) <-chan struct{}
}

// workspaceLifecycle starts and stops the background work of each workspace
// from its stored archive state. The registration watcher calls it at start,
// after each workspace notice, and on its retry, so no other code adds or
// drops a workspace once the server runs.
//
// One mutex orders the state reads and the changes of what runs. Nothing under
// it waits for a loop, a handler, or GitHub, so a workspace that takes long to
// stop does not hold up another one.
type workspaceLifecycle struct {
	// ctx is the service context. Every run derives from it.
	ctx context.Context
	// state reads the stored archive states and restore counts.
	state store.WorkspaceStateReader
	// settings reports why this server cannot run the workspace.
	settings func(ctx context.Context, id string) error
	// newChecks returns the start-up checks of one run, with retries of their
	// own, so a stop can wait for exactly those.
	newChecks func() *dispatch.StartupChecks
	// repair runs the history repairs of one workspace.
	repair   func(ctx context.Context, id string)
	runtime  workspaceRuntime
	fallback workspaceFallback
	logf     func(string, ...any)
	// recheck asks the watcher for a convergence after its retry delay.
	recheck chan struct{}
	// started hears of each workspace that began to run here. It must not wait.
	started func(id string)

	mu        sync.Mutex
	registrar *dispatch.WorkspaceQueueRegistrar
	// observed is the latest read of all states.
	observed map[string]store.WorkspaceRunState
	runs     map[string]*workspaceRun
	// ending holds the newest stopped run of a workspace until nothing of it
	// runs any more. The next run of the workspace waits for it.
	ending map[string]*workspaceRun
	// missed names each workspace seen archived. Its next run looks for what
	// happened in between.
	missed map[string]bool
	joins  sync.WaitGroup
}

// workspaceRun is one uninterrupted period in which a workspace runs here.
type workspaceRun struct {
	id string
	// restores is the restore count this run started at. A higher stored count
	// means that the workspace was archived and restored since.
	restores int64
	ctx      context.Context
	cancel   context.CancelFunc
	checks   *dispatch.StartupChecks
	previous *workspaceRun
	// work counts the start steps and issue polls that use ctx. It is added to
	// only under the lifecycle mutex while the run is current.
	work sync.WaitGroup
	// again wakes a start step that waits for a readable state.
	again chan struct{}
	// startup marks a run that began with the server.
	startup bool
	// polls is set once the timed issue intake may read the workspace.
	polls bool
	done  chan struct{}
}

// prepare makes the empty state of a lifecycle whose functions are set.
func (l *workspaceLifecycle) prepare() *workspaceLifecycle {
	l.recheck = make(chan struct{}, 1)
	l.runs, l.ending, l.missed = map[string]*workspaceRun{}, map[string]*workspaceRun{}, map[string]bool{}
	return l
}

// open reports whether the workspace may do background work now, from its
// stored state. Work that waited asks it directly before it acts, because a
// notice can arrive after the archive committed. Work that carries a run is
// open only in that run. An unreadable state is not open, and it asks the
// watcher for a retry.
func (l *workspaceLifecycle) open(ctx context.Context, id string) (bool, error) {
	return store.WorkspaceOpen(ctx, lifecycleState{l}, id)
}

// accept returns the context that carries the workspace's present run. The work
// under it ends once the workspace is archived, also after its restore.
func (l *workspaceLifecycle) accept(ctx context.Context, id string) (context.Context, bool, error) {
	run, open, err := store.AcceptWorkspaceRun(ctx, lifecycleState{l}, id)
	return store.WithWorkspaceRun(ctx, run), open, err
}

// archivedOf names the first archived workspace among ids, from one read of
// all of them.
func (l *workspaceLifecycle) archivedOf(ctx context.Context, ids ...string) (string, error) {
	return store.ArchivedWorkspaceOf(ctx, lifecycleState{l}, ids...)
}

// lifecycleState is the stored state as background work reads it. A failed read
// asks the watcher for a retry.
type lifecycleState struct{ *workspaceLifecycle }

func (s lifecycleState) WorkspaceArchived(ctx context.Context, id string) (bool, error) {
	archived, err := s.state.WorkspaceArchived(ctx, id)
	s.recheckAfter(ctx, err)
	return archived, err
}

func (s lifecycleState) WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]store.WorkspaceRunState, error) {
	states, err := s.state.WorkspaceRunStates(ctx, ids...)
	s.recheckAfter(ctx, err)
	return states, err
}

func (s lifecycleState) recheckAfter(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		s.requestRecheck()
	}
}

func (l *workspaceLifecycle) requestRecheck() {
	select {
	case l.recheck <- struct{}{}:
	default:
	}
}

// list reads the stored states and returns the workspaces that may run, by ID.
func (l *workspaceLifecycle) list(ctx context.Context) ([]core.Workspace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	states, err := l.state.WorkspaceRunStates(ctx)
	if err != nil {
		return nil, fmt.Errorf("read workspace states: %w", err)
	}
	l.observed = states
	var live []core.Workspace
	for id, state := range states {
		if state.Archived {
			l.missed[id] = true
			continue
		}
		live = append(live, core.Workspace{ID: id})
	}
	slices.SortFunc(live, func(a, b core.Workspace) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return live, nil
}

// startupWorkspaces lists the workspaces that a server start runs, with their
// settings. A live workspace whose settings do not load stops the start. An
// archived one is not read at all.
func (l *workspaceLifecycle) startupWorkspaces(ctx context.Context, load func(context.Context) (*config.Config, error)) ([]core.Workspace, map[string]*config.Config, error) {
	live, err := l.list(ctx)
	if err != nil {
		return nil, nil, err
	}
	configs := make(map[string]*config.Config, len(live))
	for _, workspace := range live {
		cfg, err := load(store.WithWorkspace(ctx, workspace.ID))
		if err != nil {
			return nil, nil, fmt.Errorf("load route config for workspace %s: %w", workspace.ID, err)
		}
		configs[workspace.ID] = cfg
	}
	return live, configs, nil
}

// adopt records the workspaces of a server start. The caller runs their checks
// and starts the runtime itself, in the order of a start.
func (l *workspaceLifecycle) adopt(live []core.Workspace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ids := make([]string, 0, len(live))
	for _, workspace := range live {
		ids = append(ids, workspace.ID)
		l.newRunLocked(workspace.ID).startup = true
	}
	l.registrar = dispatch.NewWorkspaceQueueRegistrar(ids, l.startLocked, l.logf)
	l.registrar.Drop = l.stopLocked
}

func (l *workspaceLifecycle) newRunLocked(id string) *workspaceRun {
	restores := l.observed[id].Restores
	run := &workspaceRun{id: id, restores: restores, checks: l.newChecks(), previous: l.ending[id], again: make(chan struct{}, 1), done: make(chan struct{})}
	run.ctx, run.cancel = context.WithCancel(store.WithWorkspaceRun(l.ctx, store.WorkspaceRun{ID: id, Restores: restores, State: lifecycleState{l}}))
	l.runs[id] = run
	return run
}

// converge makes the running workspaces the listed ones. It stops the archived
// ones first. A listed workspace with a higher restore count was archived and
// restored unseen, so it stops and starts again as after any restore.
func (l *workspaceLifecycle) converge(live []core.Workspace) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.ctx.Err(); err != nil {
		return err
	}
	unbroken := make([]core.Workspace, 0, len(live))
	for _, workspace := range live {
		if run, ok := l.runs[workspace.ID]; !ok || run.restores == l.observed[workspace.ID].Restores {
			unbroken = append(unbroken, workspace)
		}
	}
	err := l.registrar.Converge(unbroken)
	if len(unbroken) != len(live) {
		err = l.registrar.Converge(live)
	}
	// The states are readable, so a claim that an unreadable one refused can
	// be tried again, and so can a start step that waits.
	l.runtime.RetryDenied()
	for _, run := range l.runs {
		select {
		case run.again <- struct{}{}:
		default:
		}
	}
	return err
}

// startLocked starts a workspace that the server did not run until now. A new
// workspace starts at once. A restored one first repairs what differs and
// waits for the end of its previous run.
func (l *workspaceLifecycle) startLocked(id string) error {
	if err := l.settings(l.ctx, id); err != nil {
		message, _ := redact.New(nil).Redact(err.Error())
		return errors.New(message)
	}
	run := l.newRunLocked(id)
	if run.previous == nil && run.restores == 0 && !l.missed[id] {
		release, err := l.runtime.HoldWorkspace(id)
		if err != nil {
			run.cancel()
			delete(l.runs, id)
			return err
		}
		release()
		l.watchGitHubLocked(run)
		return nil
	}
	run.work.Add(1)
	go func() {
		defer run.work.Done()
		l.resume(run)
	}()
	return nil
}

// resume starts a restored workspace. Its loops are registered before the
// checks and work only after them, so no worker hides a difference that a
// check must report. The GitHub read follows, as at a server start. A step
// that fails is repeated alone: the steps before it are done for this restore,
// so another GitHub read would find nothing that the first one missed.
func (l *workspaceLifecycle) resume(run *workspaceRun) {
	if run.previous != nil {
		select {
		case <-run.ctx.Done():
			return
		case <-run.previous.done:
		}
	}
	var release func()
	if !l.step(run, func() (err error) {
		release, err = l.runtime.HoldWorkspace(run.id)
		return err
	}) {
		return
	}
	run.checks.RunDrift(run.ctx, []string{run.id})
	for {
		err := l.repairHistory(run)
		if err == nil {
			break
		}
		if !l.waitAgain(run, err) {
			return
		}
	}
	if !l.step(run, func() error {
		release()
		return nil
	}) {
		return
	}
	run.checks.RunGitHub(run.ctx, []string{run.id})
	l.step(run, func() error {
		delete(l.missed, run.id)
		l.watchGitHubLocked(run)
		return nil
	})
}

// step runs one start step of a run that is still current, after it read again
// that the workspace is live and was not restored a second time. Otherwise, and
// when the read or the step fails, it waits for the watcher and tries again. An
// archive or a second restore ends the run and with it the wait. The notice of
// that change can still be on its way.
func (l *workspaceLifecycle) step(run *workspaceRun, act func() error) bool {
	for {
		done, err := l.tryStep(run, act)
		if done {
			return true
		}
		if !l.waitAgain(run, err) {
			return false
		}
	}
}

func (l *workspaceLifecycle) tryStep(run *workspaceRun, act func() error) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if run.ctx.Err() != nil || l.runs[run.id] != run {
		return false, nil
	}
	open, err := store.WorkspaceOpen(run.ctx, l.state, run.id)
	if err != nil || !open {
		return false, err
	}
	err = act()
	return err == nil, err
}

// waitAgain asks the watcher for a convergence and waits until one has read the
// states. It reports whether the run goes on.
func (l *workspaceLifecycle) waitAgain(run *workspaceRun, err error) bool {
	if run.ctx.Err() != nil {
		return false
	}
	if err != nil {
		message, _ := redact.New(nil).Redact(err.Error())
		l.logf(`level=error msg="workspace start step waits for a retry after its restore" workspace=%s err=%s`, run.id, message)
	}
	l.requestRecheck()
	select {
	case <-run.ctx.Done():
		return false
	case <-run.again:
		return run.ctx.Err() == nil
	}
}

// stopLocked ends the workspace's run. It cancels the loops, the checks, and
// the timed reads, and it does not wait. A job that already runs finishes.
func (l *workspaceLifecycle) stopLocked(id string) {
	run, ok := l.runs[id]
	if !ok {
		return
	}
	delete(l.runs, id)
	run.cancel()
	queue, reads := l.runtime.DropWorkspace(id), l.fallback.Drop(id)
	l.ending[id] = run
	l.joins.Add(1)
	go func() {
		defer l.joins.Done()
		run.work.Wait()
		run.checks.Wait()
		<-queue
		<-reads
		if run.previous != nil {
			<-run.previous.done
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.ending[id] == run {
			delete(l.ending, id)
		}
		run.previous = nil
		close(run.done)
	}()
}

// each calls act for every workspace that the server start adopted and that
// still runs, in the order of their IDs.
func (l *workspaceLifecycle) each(act func(*workspaceRun)) {
	l.mu.Lock()
	var ids []string
	for id, run := range l.runs {
		if run.startup {
			ids = append(ids, id)
		}
	}
	l.mu.Unlock()
	slices.Sort(ids)
	for _, id := range ids {
		if run := l.use(id); run != nil {
			if run.startup {
				act(run)
			}
			run.work.Done()
		}
	}
}

// use returns the workspace's current run, or nil. A stop of the run then
// waits until the caller marks its work done.
func (l *workspaceLifecycle) use(id string) *workspaceRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	run, ok := l.runs[id]
	if !ok || run.ctx.Err() != nil {
		return nil
	}
	run.work.Add(1)
	return run
}

// startupRepairs runs the drift checks of every workspace and then the history
// repairs of every workspace.
func (l *workspaceLifecycle) startupRepairs() {
	l.each(func(run *workspaceRun) { run.checks.RunDrift(run.ctx, []string{run.id}) })
	l.each(func(run *workspaceRun) {
		// As after a repair that fails, the server starts and the next start
		// tries again.
		if err := l.repairHistory(run); err != nil && run.ctx.Err() == nil {
			l.logf(`level=error msg="workspace history not repaired: its state could not be read" workspace=%s`, run.id)
		}
	})
}

// repairHistory runs the history repairs of a run whose workspace is still
// live. It returns the error of the state read when it could not tell.
func (l *workspaceLifecycle) repairHistory(run *workspaceRun) error {
	open, err := l.open(run.ctx, run.id)
	if err == nil && open {
		l.repair(run.ctx, run.id)
	}
	return err
}

// startupReads makes the first GitHub read of every workspace and then starts
// its timed reads.
func (l *workspaceLifecycle) startupReads() {
	l.each(func(run *workspaceRun) { run.checks.RunGitHub(run.ctx, []string{run.id}) })
	l.each(func(run *workspaceRun) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.watchGitHubLocked(run)
	})
}

// watchGitHubLocked starts the timed GitHub reads of a run that is current.
func (l *workspaceLifecycle) watchGitHubLocked(run *workspaceRun) {
	if l.runs[run.id] != run || run.ctx.Err() != nil {
		return
	}
	l.fallback.Add(run.id)
	run.polls = true
	if l.started != nil {
		l.started(run.id)
	}
}

// polled lists the workspaces that timed issue intake reads. It answers from
// memory, so a tick with none sends no statement.
func (l *workspaceLifecycle) polled(context.Context) ([]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var ids []string
	for id, run := range l.runs {
		if run.polls {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// pollIssues wraps one issue poll of the workspace in its context. An archive
// that committed before the poll prevents it, and one during it cancels it. Each
// poll is accepted anew, because this server can hear of a restore late.
func (l *workspaceLifecycle) pollIssues(poll func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		id, _ := store.WorkspaceFromContext(ctx)
		_ = l.background(ctx, id, func(ctx context.Context) error {
			poll(ctx)
			return nil
		})
	}
}

// background runs one piece of work in the workspace's current run. It does
// nothing for a workspace that does not run here or that is archived now. The work
// ends with the run and also with ctx, which holds the caller's own time limit.
func (l *workspaceLifecycle) background(ctx context.Context, id string, work func(context.Context) error) error {
	run := l.use(id)
	if run == nil {
		return nil
	}
	defer run.work.Done()
	bounded, cancel := context.WithCancel(run.ctx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	accepted, open, err := l.accept(bounded, id)
	if err != nil || !open {
		return err
	}
	return store.RunWorkspaceWork(store.WithWorkspace(accepted, id), work)
}

// defaultWorkspaceStore is what a server start reads of its default workspace.
type defaultWorkspaceStore interface {
	WorkspaceArchived(context.Context, string) (bool, error)
	BootstrapWorkspaceConfig(context.Context, *config.Config) (bool, error)
	RuntimeConfig(context.Context, *config.Config) (*config.Config, error)
}

// loadDefaultWorkspace seeds the default workspace of the deployment file on
// the first start and loads its stored settings. An archived one is not
// loaded, because settings that no longer load must not stop the server. The
// server then starts as it does without a default workspace.
func loadDefaultWorkspace(ctx context.Context, st defaultWorkspaceStore, deployment *config.Config, configPath string, logf func(string, ...any)) (*config.Config, error) {
	ctx = store.WithWorkspace(ctx, deployment.Workspace)
	archived, err := st.WorkspaceArchived(ctx, deployment.Workspace)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read the state of the default workspace: %w", err)
	}
	if err == nil && archived {
		return withoutDefaultWorkspace(deployment, logf), nil
	}
	seeded, err := st.BootstrapWorkspaceConfig(ctx, deployment)
	if err != nil {
		return nil, fmt.Errorf("bootstrap workspace: %w", err)
	}
	if !seeded {
		// Another server can archive the workspace after the first check.
		if archived, err = st.WorkspaceArchived(ctx, deployment.Workspace); err != nil {
			return nil, fmt.Errorf("read the state of the default workspace: %w", err)
		} else if archived {
			return withoutDefaultWorkspace(deployment, logf), nil
		}
		logf("workspace %q already exists; ignoring workspace sections from %s", deployment.Workspace, configPath)
	}
	cfg, err := st.RuntimeConfig(ctx, deployment)
	if err != nil {
		return nil, fmt.Errorf("load database workspace config: %w", err)
	}
	return cfg, nil
}

func withoutDefaultWorkspace(deployment *config.Config, logf func(string, ...any)) *config.Config {
	logf("workspace %q is archived; the server starts without it", deployment.Workspace)
	cfg := *deployment
	cfg.Workspace, cfg.Repos, cfg.Monitor = "", nil, config.MonitorConfig{}
	return &cfg
}

// restoredSettingsCheck returns the check of a restore: the settings load with
// this server's deployment file, and no stage runs longer than the limit this
// server started with. It reads only its arguments.
func restoredSettingsCheck(deployment *config.Config, rescueAfter time.Duration) func(string, []byte) error {
	return func(workspace string, configYAML []byte) error {
		base := *deployment
		base.Workspace = workspace
		cfg, err := config.ParseRuntimeWorkspaceDocument(configYAML, &base, "stored workspace config")
		if err != nil {
			return err
		}
		return dispatch.ValidateQueueRescueThreshold(workspace, cfg, rescueAfter)
	}
}
