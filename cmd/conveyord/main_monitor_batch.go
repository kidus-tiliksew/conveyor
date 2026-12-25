package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

const (
	// checkReadWait is how long the first check report of a group waits for
	// others. One test run finishes its checks within minutes, and a read of
	// the base branch costs more than a hundred GitHub requests.
	checkReadWait = 4 * time.Minute
	// checkReadCapacity bounds the shared reads that run at one time. They
	// don't use the slots of the webhook applier, so they never delay an
	// automatic merge.
	checkReadCapacity = 8
)

// checkReadRetries are the waits before the second and the third attempt of one
// shared read.
var checkReadRetries = []time.Duration{time.Second, 2 * time.Second}

// checkReadKey names what one shared read covers. Reports share a read only
// when a single read answers all of them. The number of restores is part of the
// key because a report from before an archive must not run, or stop, the work of
// the restored workspace.
type checkReadKey struct {
	workspace  string
	restores   int64
	repository string
	slug       string
	base       string
}

func newCheckReadKey(ctx context.Context, repositoryName, githubRepo, base string) checkReadKey {
	workspace, _ := store.WorkspaceFromContext(ctx)
	run, _ := store.WorkspaceRunFrom(ctx, workspace)
	return checkReadKey{workspace: workspace, restores: run.Restores, repository: repositoryName, slug: strings.ToLower(githubRepo), base: base}
}

// checkReadGroup is the reports that wait for one shared read.
type checkReadGroup struct {
	// ctx is the context of the first report. That report stays in its call
	// until done closes, so its context lives as long as the group needs it.
	ctx context.Context
	due time.Time
	// early closes when a failed report ends the wait. hurried says that it
	// closed.
	early   chan struct{}
	hurried bool
	// done closes once err holds the result.
	done chan struct{}
	err  error
}

// checkReads joins the check reports of each key into groups, one read for each
// group.
//
// The lock rules:
//   - mu guards every field below it, and the hurried and err fields of every
//     group. A closed done channel also publishes err to the reports.
//   - Nobody waits, reads the database, or calls GitHub while holding mu.
//
// The owner rules:
//   - A key is in pending exactly while one goroutine owns it. The report that
//     adds the key starts that owner, under the same lock.
//   - A report joins the pending group of its key, or creates that group. It
//     never joins a group whose read has started, because that read may have
//     passed the commit of the report.
//   - The owner removes a group from pending before its read starts. A report
//     that arrives later therefore creates the next group, and its wait starts
//     no earlier than that read.
//   - The owner publishes the result, and then keeps the key when a next group
//     is pending or removes the key, in one hold of the lock. So no group is
//     ever left without an owner, and an idle key has no goroutine and no timer.
//   - When the context of a group ends, its owner answers every report of the
//     group with that error. A report whose own context still runs joins again
//     when the applier retries it.
type checkReads struct {
	// stepped observes the steps "joined" and "idle", outside the lock. Tests
	// set it to order their own steps, and nil observes nothing.
	stepped func(step string)
	// owners counts the running owners.
	owners sync.WaitGroup

	mu sync.Mutex
	// pending holds the waiting group of each owned key, or nil while the
	// owner reads and no report waits.
	pending map[checkReadKey]*checkReadGroup
	// hurried holds the start of the latest read that a failed report brought
	// forward. It outlives the owner, so that a quiet moment does not allow a
	// second one within checkReadWait.
	hurried map[checkReadKey]time.Time
	// slots bounds the running reads. The first report sets it, and nothing
	// changes it later, so an owner uses it without mu.
	slots chan struct{}
}

func (r *checkReads) step(step string) {
	if r.stepped != nil {
		r.stepped(step)
	}
}

// joinCheckRead adds one check report to the next shared read of key and
// returns the result of that read. A failed report ends the wait of its group.
// A rerun can still replace the failure before the read reaches its commit, but
// that time is then the length of a read and not the whole wait. An early read
// happens at most once in checkReadWait for each key, so constant failures don't
// bring back a read for each report.
func (p *monitorPoller) joinCheckRead(ctx context.Context, key checkReadKey, failed bool) error {
	r := &p.checkReads
	r.mu.Lock()
	if r.pending == nil {
		r.pending = map[checkReadKey]*checkReadGroup{}
		r.hurried = map[checkReadKey]time.Time{}
		r.slots = make(chan struct{}, checkReadCapacity)
	}
	now := p.now()
	group, owned := r.pending[key]
	if group == nil {
		group = &checkReadGroup{ctx: ctx, due: now.Add(checkReadWait), early: make(chan struct{}), done: make(chan struct{})}
		r.pending[key] = group
	}
	if failed && !group.hurried && r.mayHurry(key, now) {
		group.hurried = true
		close(group.early)
	}
	if !owned {
		r.owners.Add(1)
		go p.ownCheckReads(key)
	}
	r.mu.Unlock()
	r.step("joined")
	select {
	case <-group.done:
		return group.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// mayHurry reports whether a failed report of key can end a wait now. It drops
// the times that no longer decide anything. The caller holds mu.
func (r *checkReads) mayHurry(key checkReadKey, now time.Time) bool {
	for other, at := range r.hurried {
		if now.Sub(at) >= checkReadWait {
			delete(r.hurried, other)
		}
	}
	_, recent := r.hurried[key]
	return !recent
}

// ownCheckReads reads for one group after the other until no group of key
// waits.
func (p *monitorPoller) ownCheckReads(key checkReadKey) {
	r := &p.checkReads
	defer r.owners.Done()
	for {
		r.mu.Lock()
		group := r.pending[key]
		r.mu.Unlock()
		err := p.awaitCheckRead(group)
		started := err == nil

		r.mu.Lock()
		r.pending[key] = nil
		if started && group.hurried {
			r.hurried[key] = p.now()
		}
		r.mu.Unlock()
		if started {
			err = p.readChecks(group.ctx, key)
			<-r.slots
		}

		r.mu.Lock()
		group.err = err
		close(group.done)
		if r.pending[key] != nil {
			r.mu.Unlock()
			continue
		}
		delete(r.pending, key)
		r.mu.Unlock()
		r.step("idle")
		return
	}
}

// awaitCheckRead returns nil once the read of group can start, with a slot
// taken. An error means that the context of the group ended first.
func (p *monitorPoller) awaitCheckRead(group *checkReadGroup) error {
	select {
	case <-group.early:
	default:
		if wait := group.due.Sub(p.now()); wait > 0 {
			fired, stop := p.timer(wait)
			defer stop()
			select {
			case <-fired:
			case <-group.early:
			case <-group.ctx.Done():
				return group.ctx.Err()
			}
		}
	}
	select {
	case p.checkReads.slots <- struct{}{}:
		return nil
	case <-group.ctx.Done():
		return group.ctx.Err()
	}
}

// readChecks reads the repository of key once for a whole group and retries a
// failed read. It owns the retries, because each report retrying for itself
// would start a read of its own. Each attempt takes the settings once and reads
// only when they still name the repository of key, because the monitor can have
// been turned off or changed during the wait. A repository that was configured
// under another name since then has its own tasks and drift, and its own reports.
func (p *monitorPoller) readChecks(ctx context.Context, key checkReadKey) error {
	for attempt := 0; ; attempt++ {
		err := store.RunWorkspaceWork(ctx, func(ctx context.Context) error {
			if err := store.CheckWorkspaceRun(ctx); err != nil {
				return err
			}
			current, err := p.Config(ctx)
			if err != nil {
				return err
			}
			repositoryName, _, ok := monitoredFor(current, key.slug, func(base string) bool { return base == key.base })
			if !ok || repositoryName != key.repository {
				return nil
			}
			return p.pollRepository(ctx, key.workspace, current, key.repository, false)
		})
		if err == nil || ctx.Err() != nil || store.WorkspaceWorkOver(err) {
			return err
		}
		if attempt >= len(checkReadRetries) {
			return githubtrigger.RetriesSpent(err)
		}
		if sleepErr := p.sleep(ctx, checkReadRetries[attempt]); sleepErr != nil {
			return sleepErr
		}
	}
}

func (p *monitorPoller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *monitorPoller) timer(wait time.Duration) (<-chan time.Time, func()) {
	if p.Timer != nil {
		return p.Timer(wait)
	}
	timer := time.NewTimer(wait)
	return timer.C, func() { timer.Stop() }
}
