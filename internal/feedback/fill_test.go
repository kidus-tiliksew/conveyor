package feedback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// proofForge is the stub forge with the commit proof of the GitHub
// repository fill. It answers each proof with answer and records it.
type proofForge struct {
	*stubForge
	mu       sync.Mutex
	answer   func(slug, commit string) (github.CommitProof, error)
	proofs   []string
	notReady error
}

func (p *proofForge) ProveCommit(_ context.Context, slug, commit string) (github.CommitProof, error) {
	p.mu.Lock()
	p.proofs = append(p.proofs, slug+"|"+commit)
	answer := p.answer
	p.mu.Unlock()
	return answer(slug, commit)
}

func (p *proofForge) Ready(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.notReady
}

func (p *proofForge) proofCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.proofs)
}

func (p *proofForge) answerWith(answer func(slug, commit string) (github.CommitProof, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

var fillCommit = sha("abc123456789")

// fillFixture is a workspace with one legacy answer: the api version
// resolved to fillCommit in the configured repository conveyor, stored
// before the GitHub repository was recorded.
type fillFixture struct {
	*workFixture
	prover *proofForge
	repos  []Repository
	held   func(time.Time) bool
	ref    store.FeedbackVersionRef
}

func newFillFixture(t *testing.T) *fillFixture {
	t.Helper()
	f := &fillFixture{workFixture: newWorkFixture(t)}
	f.prover = &proofForge{stubForge: f.forge, answer: func(_, commit string) (github.CommitProof, error) { return github.CommitProof{Commit: commit}, nil }}
	// The configured slug is mixed case; the fill stores it in lower case.
	f.repos = []Repository{{Name: "conveyor", Slug: "Acme/Conveyor"}, {Name: "app", Slug: "acme/app"}}
	f.ref = store.FeedbackVersionRef{EnvironmentID: f.environment.ID, Service: "api", FeedbackVersion: store.FeedbackVersion{Repository: "conveyor", Commit: fillCommit[:12]}}
	f.record()
	if err := f.st.RecordFeedbackResolution(f.ctx, store.FeedbackResolution{FeedbackVersionRef: f.ref, ResolvedRepository: "conveyor", ResolvedCommit: fillCommit, AttemptedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	f.advance(time.Second)
	return f
}

// record stores an accepted signal that names the api version at the clock.
func (f *fillFixture) record() store.FeedbackSignal {
	f.t.Helper()
	signal := store.FeedbackSignal{EnvironmentID: f.environment.ID, KeyID: f.key.ID, ArrivedAt: f.clock(), NextSignalSeconds: 60, Services: []store.FeedbackSignalService{{Name: "api", Repository: "conveyor", Versions: []store.FeedbackSignalVersion{commitVersion(fillCommit)}}}}
	if err := f.st.RecordFeedbackSignal(f.ctx, signal); err != nil {
		f.t.Fatal(err)
	}
	signal.ArrivedAt = store.EnvironmentTime(signal.ArrivedAt)
	return signal
}

func (f *fillFixture) fillWork() Work {
	work := f.work()
	work.Forge, work.Held = f.prover, f.held
	return work
}

// run records a signal naming the version and runs the background work.
func (f *fillFixture) run() error {
	f.t.Helper()
	signal := f.record()
	return f.fillWork().ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos})
}

func (f *fillFixture) mustRun() {
	f.t.Helper()
	if err := f.run(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fillFixture) stored() store.FeedbackResolution {
	f.t.Helper()
	return f.resolution(fillCommit)
}

// requireOnlySlug proves the stored answer differs from before only in its
// GitHub repository, which is now slug.
func (f *fillFixture) requireOnlySlug(before store.FeedbackResolution, slug string) {
	f.t.Helper()
	after := f.stored()
	before.ResolvedGitHubRepository = slug
	if after.FeedbackVersionRef != before.FeedbackVersionRef || after.ResolvedRepository != before.ResolvedRepository || after.ResolvedCommit != before.ResolvedCommit ||
		after.ResolvedGitHubRepository != before.ResolvedGitHubRepository || after.Reason != before.Reason || !after.AttemptedAt.Equal(before.AttemptedAt) || !after.NextAttemptAt.Equal(before.NextAttemptAt) {
		f.t.Fatalf("stored=%+v, want %+v", after, before)
	}
}

// TestFillProvesTheStoredCommit covers component-production-feedback
// invariant 8 and component-feedback-reports invariant 13: a resolved
// version with no GitHub repository that a signal names gains the
// configured repository, in lower case, from exactly one App-backed commit
// read that returns its stored commit, and nothing else on the row
// changes. A filled version never reads again.
func TestFillProvesTheStoredCommit(t *testing.T) {
	f := newFillFixture(t)
	before := f.stored()
	f.mustRun()
	if got := f.prover.proofs; len(got) != 1 || got[0] != "acme/conveyor|"+fillCommit {
		t.Fatalf("proofs=%v, want one read of the stored commit in acme/conveyor", got)
	}
	f.requireOnlySlug(before, "acme/conveyor")
	// The resolving path never ran: the version was resolved.
	if reads, _ := f.forge.calls(); reads != 0 {
		t.Fatalf("resolving reads=%d, want none", reads)
	}
	f.advance(time.Hour)
	f.mustRun()
	if f.prover.proofCount() != 1 {
		t.Fatalf("a filled version was read again: proofs=%d", f.prover.proofCount())
	}
}

// TestFillOutcomes is the table of every way a fill attempt can end: what
// is stored, whether the attempt is spent, and when the next one may run.
// Only the exact commit stores a repository. A spent attempt waits exactly
// 10 minutes, or until a later retry time GitHub stated; an attempt that
// was never admitted can run at the next signal.
func TestFillOutcomes(t *testing.T) {
	other := sha("fff")
	for _, tc := range []struct {
		name string
		// setup changes the fixture before the first run.
		setup  func(f *fillFixture)
		answer func(slug, commit string) (github.CommitProof, error)
		// read is whether the first run sends the proof read.
		read bool
		// slug is the stored GitHub repository after the first run.
		slug string
		// spent is whether the first run spends the version's attempt.
		spent bool
		// retry is a retry time GitHub stated, after the first run's time.
		retry time.Duration
		// rateLimited is whether the first run returns ErrRateLimited.
		rateLimited bool
	}{
		{name: "exact commit", read: true, slug: "acme/conveyor", spent: true},
		{name: "missing commit (404)", answer: failWith(github.StatusError(404, errors.New("not found"))), read: true, spent: true},
		{name: "missing commit (422)", answer: failWith(github.CommitNotFoundError(fillCommit)), read: true, spent: true},
		{name: "another commit", answer: func(string, string) (github.CommitProof, error) { return github.CommitProof{Commit: other}, nil }, read: true, spent: true},
		{name: "a malformed commit ID", answer: func(string, string) (github.CommitProof, error) { return github.CommitProof{Commit: "ABC"}, nil }, read: true, spent: true},
		{name: "an abbreviated commit ID", answer: func(_, commit string) (github.CommitProof, error) {
			return github.CommitProof{Commit: commit[:12]}, nil
		}, read: true, spent: true},
		{name: "forge_request", answer: failWith(&github.Error{Category: github.ForgeRequest, Err: errors.New("transport")}), read: true, spent: true},
		{name: "forge_status", answer: failWith(github.StatusError(502, errors.New("bad gateway"))), read: true, spent: true},
		{name: "forge_response", answer: failWith(&github.Error{Category: github.ForgeResponse, Err: errors.New("malformed")}), read: true, spent: true},
		{name: "forge_permission", answer: failWith(github.PermissionError(errors.New("no access"))), read: true, spent: true},
		{name: "forge_rate_limited with a retry time", answer: failWith(github.RateLimitedError(statusBase.Add(time.Second+30*time.Minute), errors.New("rate limit"))), read: true, spent: true, retry: 30 * time.Minute, rateLimited: true},
		{name: "forge_rate_limited with no time", answer: failWith(github.RateLimitedError(time.Time{}, errors.New("rate limit"))), read: true, spent: true, rateLimited: true},
		{name: "forge_status with a stated retry time", answer: failWith(&github.Error{Category: github.ForgeStatus, RetryAt: statusBase.Add(time.Second + 20*time.Minute), Err: errors.New("unavailable")}), read: true, spent: true, retry: 20 * time.Minute},
		{name: "exact commit with a stated retry time", answer: func(_, commit string) (github.CommitProof, error) {
			return github.CommitProof{Commit: commit, RetryAt: statusBase.Add(time.Second + 20*time.Minute)}, nil
		}, read: true, slug: "acme/conveyor", spent: true, retry: 20 * time.Minute},
		{name: "no App, found before the read", setup: func(f *fillFixture) { f.prover.notReady = ErrNoGitHubApp }},
		{name: "no App, found by the read", answer: failWith(fmt.Errorf("%w: token", ErrNoGitHubApp)), read: true, spent: true},
		{name: "removed mapping", setup: func(f *fillFixture) { f.repos = []Repository{{Name: "app", Slug: "acme/app"}} }},
		{name: "mapping with no slug", setup: func(f *fillFixture) { f.repos[0].Slug = "" }},
		{name: "malformed mapping", setup: func(f *fillFixture) { f.repos[0].Slug = "acme/conveyor/extra" }},
		{name: "quoted mapping", setup: func(f *fillFixture) { f.repos[0].Slug = `"acme/conveyor"` }},
		{name: "padded mapping", setup: func(f *fillFixture) { f.repos[0].Slug = " acme/conveyor" }},
		{name: "mapping with a space inside", setup: func(f *fillFixture) { f.repos[0].Slug = "acme/con veyor" }},
		{name: "workspace retry hold", setup: func(f *fillFixture) { f.held = func(time.Time) bool { return true } }},
		{name: "allowance refusal", setup: func(f *fillFixture) { f.spendAllowance() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFillFixture(t)
			if tc.answer != nil {
				f.prover.answerWith(tc.answer)
			}
			if tc.setup != nil {
				tc.setup(f)
			}
			start := f.clock()
			before := f.stored()
			err := f.run()
			if tc.rateLimited != errors.Is(err, ErrRateLimited) || (!tc.rateLimited && err != nil) {
				t.Fatalf("err=%v, want rate limited %v", err, tc.rateLimited)
			}
			if got := f.prover.proofCount(); got != map[bool]int{true: 1, false: 0}[tc.read] {
				t.Fatalf("proofs=%d, want read %v", got, tc.read)
			}
			f.requireOnlySlug(before, tc.slug)
			if tc.slug != "" {
				return
			}
			// What follows needs a successful read, a usable mapping, an
			// App, no hold, and room in the allowance.
			f.prover.answerWith(func(_, commit string) (github.CommitProof, error) { return github.CommitProof{Commit: commit}, nil })
			f.prover.notReady, f.held = nil, nil
			f.repos = []Repository{{Name: "conveyor", Slug: "Acme/Conveyor"}, {Name: "app", Slug: "acme/app"}}
			reads := f.prover.proofCount()
			next := 10 * time.Minute
			if tc.retry > next {
				next = tc.retry
			}
			if !tc.spent {
				if tc.name == "allowance refusal" {
					// The minute of the spent requests passes.
					f.advance(time.Minute + time.Second)
				}
				f.mustRun()
				if f.prover.proofCount() != reads+1 || f.stored().ResolvedGitHubRepository != "acme/conveyor" {
					t.Fatalf("an attempt that was not spent kept the version waiting: proofs=%d stored=%+v", f.prover.proofCount(), f.stored())
				}
				return
			}
			// Before the next allowed time nothing is read. The attempt is
			// recorded at the store's admission time, a moment after start,
			// so the 10-minute limit keeps a second of slack; GitHub's retry
			// time is its own, so the read runs at exactly that time.
			f.setClock(start.Add(next - time.Second))
			f.mustRun()
			if f.prover.proofCount() != reads {
				t.Fatalf("a read ran before %v after the spent attempt", next)
			}
			allowed := start.Add(next)
			if tc.retry <= 10*time.Minute {
				allowed = allowed.Add(time.Second)
			}
			f.setClock(allowed)
			f.mustRun()
			if f.prover.proofCount() != reads+1 || f.stored().ResolvedGitHubRepository != "acme/conveyor" {
				t.Fatalf("no fill at exactly %v after the spent attempt: proofs=%d stored=%+v", next, f.prover.proofCount(), f.stored())
			}
		})
	}
}

func failWith(err error) func(string, string) (github.CommitProof, error) {
	return func(string, string) (github.CommitProof, error) { return github.CommitProof{}, err }
}

func (f *fillFixture) setClock(at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = at
}

// spendAllowance admits the workspace's 60 requests of this minute.
func (f *fillFixture) spendAllowance() {
	f.t.Helper()
	keys := make([]store.FeedbackComparisonKey, store.FeedbackComparisonsPerMinute)
	for i := range keys {
		keys[i] = store.FeedbackComparisonKey{Repository: "acme/conveyor", Base: sha(fmt.Sprintf("b%03d", i)), Head: fillCommit}
	}
	admitted, err := f.st.AdmitFeedbackComparisons(f.ctx, keys, f.clock(), 0)
	if err != nil || len(admitted) != store.FeedbackComparisonsPerMinute {
		f.t.Fatalf("admitted=%d err=%v", len(admitted), err)
	}
}

// TestFillSkipsVersionsThatNeedNone covers the boundary of the fill: an
// unresolved version, a version without a stored answer, and a version
// that holds its GitHub repository send no proof read, and the resolving
// path and its answer stay as they were.
func TestFillSkipsVersionsThatNeedNone(t *testing.T) {
	f := newFillFixture(t)
	// The legacy version already holds a repository.
	if _, err := f.st.FillFeedbackGitHubRepository(f.ctx, f.ref, fillCommit, "acme/old"); err != nil {
		t.Fatal(err)
	}
	unresolved := sha("def456789012")
	absent := sha("ab9876543210")
	f.forge.fail["Acme/Conveyor|"+unresolved[:12]] = github.StatusError(502, errors.New("bad gateway"))
	f.forge.fail["Acme/Conveyor|"+absent[:12]] = github.StatusError(502, errors.New("bad gateway"))
	signal := store.FeedbackSignal{EnvironmentID: f.environment.ID, KeyID: f.key.ID, ArrivedAt: f.clock(), NextSignalSeconds: 60, Services: []store.FeedbackSignalService{{Name: "api", Repository: "conveyor", Versions: []store.FeedbackSignalVersion{commitVersion(fillCommit), commitVersion(unresolved), commitVersion(absent)}}}}
	if err := f.st.RecordFeedbackSignal(f.ctx, signal); err != nil {
		t.Fatal(err)
	}
	signal.ArrivedAt = store.EnvironmentTime(signal.ArrivedAt)
	if err := f.fillWork().ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos}); err != nil {
		t.Fatal(err)
	}
	if f.prover.proofCount() != 0 {
		t.Fatalf("proofs=%v, want none", f.prover.proofs)
	}
	if got := f.stored(); got.ResolvedGitHubRepository != "acme/old" {
		t.Fatalf("stored=%+v, want the repository kept", got)
	}
	// The two other versions took the resolving path and stayed
	// unresolved with the failure's category.
	for _, commit := range []string{unresolved, absent} {
		if got := f.resolution(commit); got.Resolved() || got.Reason != string(github.ForgeStatus) || got.ResolvedGitHubRepository != "" {
			t.Fatalf("resolution=%+v", got)
		}
	}
}

// TestFillMalformedStoredCommitReadsNothing covers a stored commit that is
// no full commit ID where the fill reads it: it proves nothing and reads
// nothing. A backend refuses to store such a row, so a stub store serves
// it.
func TestFillMalformedStoredCommitReadsNothing(t *testing.T) {
	f := newFillFixture(t)
	work := f.fillWork()
	malformed := store.FeedbackResolution{FeedbackVersionRef: f.ref, ResolvedRepository: "conveyor", ResolvedCommit: strings.ToUpper(fillCommit)}
	inputs := store.FeedbackInputs{Resolutions: []store.FeedbackResolution{malformed}}
	if err := work.fillGitHubRepositories(f.ctx, SignalRequest{Repositories: f.repos}, []store.FeedbackVersionRef{f.ref}, inputs); err != nil {
		t.Fatal(err)
	}
	if f.prover.proofCount() != 0 {
		t.Fatalf("proofs=%v, want none for a malformed stored commit", f.prover.proofs)
	}
}

// TestFillConcurrentJobsSpendOneAttempt covers two and more jobs for one
// version at once: one proof read runs, and the repository is stored once.
func TestFillConcurrentJobsSpendOneAttempt(t *testing.T) {
	f := newFillFixture(t)
	release := make(chan struct{})
	f.prover.answerWith(func(_, commit string) (github.CommitProof, error) {
		<-release
		return github.CommitProof{Commit: commit}, nil
	})
	signal := f.record()
	request := SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos}
	const jobs = 6
	var wg sync.WaitGroup
	errs := make(chan error, jobs)
	for range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- f.fillWork().ProcessSignal(f.ctx, request)
		}()
	}
	// Every job that is not reading has finished before the one read
	// returns.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if f.prover.proofCount() != 1 {
		t.Fatalf("proofs=%d, want one for concurrent jobs", f.prover.proofCount())
	}
	if got := f.stored(); got.ResolvedGitHubRepository != "acme/conveyor" {
		t.Fatalf("stored=%+v", got)
	}
}

// TestFillAgainstASlugAnotherJobSet covers a fill whose read returns after
// another job stored a repository: the store keeps the first repository,
// and no second attempt is spent.
func TestFillAgainstASlugAnotherJobSet(t *testing.T) {
	f := newFillFixture(t)
	f.prover.answerWith(func(_, commit string) (github.CommitProof, error) {
		// Another job stores its repository while this read runs.
		if _, err := f.st.FillFeedbackGitHubRepository(f.ctx, f.ref, fillCommit, "acme/first"); err != nil {
			t.Error(err)
		}
		return github.CommitProof{Commit: commit}, nil
	})
	f.mustRun()
	if got := f.stored(); got.ResolvedGitHubRepository != "acme/first" {
		t.Fatalf("stored=%+v, want the repository the other job set", got)
	}
	f.advance(time.Hour)
	f.mustRun()
	if f.prover.proofCount() != 1 {
		t.Fatalf("proofs=%d, want no attempt after the other job's fill", f.prover.proofCount())
	}
	// An admission once a repository is stored is refused and charges
	// nothing.
	if admitted, err := f.st.AdmitFeedbackFill(f.ctx, f.ref, fillCommit, f.clock()); err != nil || admitted {
		t.Fatalf("admitted=%v err=%v", admitted, err)
	}
}

// TestFillAgainstAnOrdinaryResolution covers the fill beside the resolving
// path for the same version: a version the signal resolves in the same job
// stores its repository from that read and sends no proof, and a resolved
// answer never changes its commit or repository name.
func TestFillAgainstAnOrdinaryResolution(t *testing.T) {
	f := newWorkFixture(t)
	prover := &proofForge{stubForge: f.forge, answer: func(_, commit string) (github.CommitProof, error) { return github.CommitProof{Commit: commit}, nil }}
	commit := sha("abc123456789")
	f.forge.chain("acme/conveyor", "", commit)
	signal := store.FeedbackSignal{EnvironmentID: f.environment.ID, KeyID: f.key.ID, ArrivedAt: f.clock(), NextSignalSeconds: 60, Services: []store.FeedbackSignalService{{Name: "api", Repository: "conveyor", Versions: []store.FeedbackSignalVersion{commitVersion(commit)}}}}
	if err := f.st.RecordFeedbackSignal(f.ctx, signal); err != nil {
		t.Fatal(err)
	}
	signal.ArrivedAt = store.EnvironmentTime(signal.ArrivedAt)
	work := f.work()
	work.Forge = prover
	if err := work.ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: []Repository{{Name: "conveyor", Slug: "acme/conveyor"}}}); err != nil {
		t.Fatal(err)
	}
	if got := f.resolution(commit); !got.Resolved() || got.ResolvedGitHubRepository != "acme/conveyor" || got.ResolvedCommit != commit {
		t.Fatalf("resolution=%+v", got)
	}
	if prover.proofCount() != 0 {
		t.Fatalf("proofs=%d, want none for a version resolved with its repository", prover.proofCount())
	}
}

// failingFillStore fails the named store calls of the fill step.
type failingFillStore struct {
	store.FeedbackStore
	admit, retry, fill error
}

func (s failingFillStore) AdmitFeedbackFill(ctx context.Context, ref store.FeedbackVersionRef, commit string, now time.Time) (bool, error) {
	if s.admit != nil {
		return false, s.admit
	}
	return s.FeedbackStore.AdmitFeedbackFill(ctx, ref, commit, now)
}

func (s failingFillStore) RecordFeedbackFillRetry(ctx context.Context, ref store.FeedbackVersionRef, retryAt time.Time) error {
	if s.retry != nil {
		return s.retry
	}
	return s.FeedbackStore.RecordFeedbackFillRetry(ctx, ref, retryAt)
}

func (s failingFillStore) FillFeedbackGitHubRepository(ctx context.Context, ref store.FeedbackVersionRef, commit, slug string) (bool, error) {
	if s.fill != nil {
		return false, s.fill
	}
	return s.FeedbackStore.FillFeedbackGitHubRepository(ctx, ref, commit, slug)
}

// TestFillStoreFailuresKeepTheForgeOutcome covers review round 1 finding 2
// and every other store call of the fill step: a store failure is
// returned and logged, and it never replaces or drops the forge outcome
// the job stop needs. A rate limit with a failed retry record still
// returns ErrRateLimited with GitHub's time, so the job stop holds the
// workspace; an exact proof still stores its repository when only its
// retry record failed; and a failed admission sends no read.
func TestFillStoreFailuresKeepTheForgeOutcome(t *testing.T) {
	down := errors.New("store unavailable")
	for _, tc := range []struct {
		name   string
		store  failingFillStore
		answer func(slug, commit string) (github.CommitProof, error)
		// read is whether the proof read is sent; limited whether the job
		// stops with ErrRateLimited at GitHub's time; slug the stored
		// repository after the run; logged whether the store failure is
		// logged by the fill step.
		read, limited, logged bool
		slug                  string
	}{
		{name: "rate limit with a failed retry record", store: failingFillStore{retry: down}, answer: failWith(github.RateLimitedError(statusBase.Add(time.Second+30*time.Minute), errors.New("rate limit"))), read: true, limited: true, logged: true},
		{name: "status failure with a failed retry record", store: failingFillStore{retry: down}, answer: failWith(&github.Error{Category: github.ForgeStatus, RetryAt: statusBase.Add(time.Second + 20*time.Minute), Err: errors.New("unavailable")}), read: true, logged: true},
		{name: "another commit with a failed retry record", store: failingFillStore{retry: down}, answer: func(string, string) (github.CommitProof, error) {
			return github.CommitProof{Commit: sha("fff"), RetryAt: statusBase.Add(time.Second + 20*time.Minute)}, nil
		}, read: true, logged: true},
		{name: "exact commit with a failed retry record", store: failingFillStore{retry: down}, answer: func(_, commit string) (github.CommitProof, error) {
			return github.CommitProof{Commit: commit, RetryAt: statusBase.Add(time.Second + 20*time.Minute)}, nil
		}, read: true, logged: true, slug: "acme/conveyor"},
		{name: "exact commit with a failed fill write", store: failingFillStore{fill: down}, read: true},
		{name: "failed admission", store: failingFillStore{admit: down}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFillFixture(t)
			if tc.answer != nil {
				f.prover.answerWith(tc.answer)
			}
			tc.store.FeedbackStore = f.st
			signal := f.record()
			work := f.fillWork()
			work.Store = tc.store
			err := work.ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos})
			if !errors.Is(err, down) {
				t.Fatalf("err=%v, want the store failure reported", err)
			}
			if limited := errors.Is(err, ErrRateLimited); limited != tc.limited {
				t.Fatalf("err=%v rate limited=%v, want %v", err, limited, tc.limited)
			}
			if tc.limited {
				if retryAt, ok := github.RateLimitRetryAt(err); !ok || !retryAt.Equal(statusBase.Add(time.Second+30*time.Minute)) {
					t.Fatalf("retry time %v ok=%v, want GitHub's time kept", retryAt, ok)
				}
			}
			if got := f.prover.proofCount(); got != map[bool]int{true: 1, false: 0}[tc.read] {
				t.Fatalf("proofs=%d, want read %v", got, tc.read)
			}
			if got := f.stored().ResolvedGitHubRepository; got != tc.slug {
				t.Fatalf("stored repository=%q, want %q", got, tc.slug)
			}
			logged := false
			f.mu.Lock()
			for _, line := range f.logs {
				if strings.Contains(line, "outcome=store_failed step=retry_time") {
					logged = true
				}
			}
			f.mu.Unlock()
			if logged != tc.logged {
				t.Fatalf("logs=%v, want the retry store failure logged %v", f.logs, tc.logged)
			}
		})
	}
}

// orderingFillStore records each store call of the fill step after the
// proof read, in order, on events, and fails the named ones.
type orderingFillStore struct {
	store.FeedbackStore
	events      *[]string
	admit       error
	retry, fill error
}

func (s orderingFillStore) AdmitFeedbackFill(ctx context.Context, ref store.FeedbackVersionRef, commit string, now time.Time) (bool, error) {
	if s.admit != nil {
		return false, s.admit
	}
	return s.FeedbackStore.AdmitFeedbackFill(ctx, ref, commit, now)
}

func (s orderingFillStore) RecordFeedbackFillRetry(ctx context.Context, ref store.FeedbackVersionRef, retryAt time.Time) error {
	*s.events = append(*s.events, "retry")
	if s.retry != nil {
		return s.retry
	}
	return s.FeedbackStore.RecordFeedbackFillRetry(ctx, ref, retryAt)
}

func (s orderingFillStore) FillFeedbackGitHubRepository(ctx context.Context, ref store.FeedbackVersionRef, commit, slug string) (bool, error) {
	*s.events = append(*s.events, "fill")
	if s.fill != nil {
		return false, s.fill
	}
	return s.FeedbackStore.FillFeedbackGitHubRepository(ctx, ref, commit, slug)
}

// TestFillHoldsTheWorkspaceBeforeAnyStoreCall covers review round 2: the
// workspace hold takes effect the moment the proof read returns a rate
// limit, before any store call. Each outcome of the read is listed with
// the order of the hold and the store calls after the read: a rate limit
// with a stated time holds before its retry save, also when that save
// fails, and keeps both errors; a rate limit with no time holds and saves
// nothing; an outcome that is no rate limit sets no hold; a failed
// admission sends no read and sets no hold; and a failed fill write
// follows only an exact proof, never a rate limit.
func TestFillHoldsTheWorkspaceBeforeAnyStoreCall(t *testing.T) {
	down := errors.New("store unavailable")
	limitedAt := statusBase.Add(time.Second + 30*time.Minute)
	for _, tc := range []struct {
		name               string
		admit, retry, fill error
		answer             func(slug, commit string) (github.CommitProof, error)
		events             []string
		limited, storeErr  bool
	}{
		{name: "rate limit with a stated time", answer: failWith(github.RateLimitedError(limitedAt, errors.New("rate limit"))), events: []string{"hold", "retry"}, limited: true},
		{name: "rate limit with a stated time and a failed retry save", retry: down, answer: failWith(github.RateLimitedError(limitedAt, errors.New("rate limit"))), events: []string{"hold", "retry"}, limited: true, storeErr: true},
		{name: "rate limit with no stated time", answer: failWith(github.RateLimitedError(time.Time{}, errors.New("rate limit"))), events: []string{"hold"}, limited: true},
		{name: "rate limit with no stated time and a failing store", retry: down, fill: down, answer: failWith(github.RateLimitedError(time.Time{}, errors.New("rate limit"))), events: []string{"hold"}, limited: true},
		{name: "status failure with a stated time", answer: failWith(&github.Error{Category: github.ForgeStatus, RetryAt: limitedAt, Err: errors.New("unavailable")}), events: []string{"retry"}},
		{name: "failed admission", admit: down, answer: failWith(github.RateLimitedError(limitedAt, errors.New("rate limit"))), events: []string{}, storeErr: true},
		{name: "exact commit and a failed fill write", fill: down, events: []string{"fill"}, storeErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFillFixture(t)
			if tc.answer != nil {
				f.prover.answerWith(tc.answer)
			}
			events := []string{}
			signal := f.record()
			work := f.fillWork()
			work.Store = orderingFillStore{FeedbackStore: f.st, events: &events, admit: tc.admit, retry: tc.retry, fill: tc.fill}
			var held []error
			work.HoldRateLimit = func(err error) {
				events = append(events, "hold")
				held = append(held, err)
			}
			err := work.ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos})
			if fmt.Sprint(events) != fmt.Sprint(tc.events) {
				t.Fatalf("events=%v, want %v", events, tc.events)
			}
			if errors.Is(err, ErrRateLimited) != tc.limited || errors.Is(err, down) != tc.storeErr {
				t.Fatalf("err=%v, want rate limited %v and store failure %v", err, tc.limited, tc.storeErr)
			}
			if tc.limited {
				retryAt, ok := github.RateLimitRetryAt(held[0])
				want, _ := github.RateLimitRetryAt(err)
				if len(held) != 1 || !ok || !retryAt.Equal(want) {
					t.Fatalf("held=%v, want the rate limit with GitHub's time %v", held, want)
				}
			}
		})
	}
}

// TestFillRechecksTheHoldBeforeTheRead covers a hold another job sets
// while this one waits for its admission: the hold is checked again just
// before the proof read, no request is sent, and the admitted attempt is
// spent, so the version waits its 10 minutes.
func TestFillRechecksTheHoldBeforeTheRead(t *testing.T) {
	f := newFillFixture(t)
	checks := 0
	f.held = func(time.Time) bool {
		checks++
		// Free at the first check, held by the time of the second.
		return checks > 1
	}
	f.mustRun()
	if checks != 2 || f.prover.proofCount() != 0 {
		t.Fatalf("checks=%d proofs=%d, want the hold checked again and no read", checks, f.prover.proofCount())
	}
	if admitted, err := f.st.AdmitFeedbackFill(f.ctx, f.ref, fillCommit, f.clock()); err != nil || admitted {
		t.Fatalf("admitted=%v err=%v, want the attempt spent", admitted, err)
	}
}

// slowReadyForge is a proof forge whose readiness check takes time on the
// fixture's clock, as an installation token request does.
type slowReadyForge struct {
	*proofForge
	f    *fillFixture
	took time.Duration
}

func (s slowReadyForge) Ready(context.Context) error {
	s.f.advance(s.took)
	return nil
}

// TestFillAdmitsAtTheTimeTheReadCanStart covers the admission time: the
// clock is read after readiness, so the attempt counts and is recorded
// when the read can start, and the 10 minutes run from then.
func TestFillAdmitsAtTheTimeTheReadCanStart(t *testing.T) {
	f := newFillFixture(t)
	start := f.clock()
	f.prover.answerWith(failWith(github.StatusError(502, errors.New("bad gateway"))))
	work := f.fillWork()
	work.Forge = slowReadyForge{proofForge: f.prover, f: f, took: 2 * time.Second}
	signal := f.record()
	if err := work.ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos}); err != nil {
		t.Fatal(err)
	}
	if f.prover.proofCount() != 1 {
		t.Fatalf("proofs=%d, want one", f.prover.proofCount())
	}
	// The attempt was recorded at start+2s, plus the moment the store took:
	// refused half a second before start+2s+10m, which an attempt recorded
	// at start would admit, and admitted a second after it.
	recorded := start.Add(2 * time.Second)
	if admitted, err := f.st.AdmitFeedbackFill(f.ctx, f.ref, fillCommit, recorded.Add(10*time.Minute-500*time.Millisecond)); err != nil || admitted {
		t.Fatalf("admitted=%v err=%v before 10 minutes from the read's start", admitted, err)
	}
	if admitted, err := f.st.AdmitFeedbackFill(f.ctx, f.ref, fillCommit, recorded.Add(10*time.Minute+time.Second)); err != nil || !admitted {
		t.Fatalf("admitted=%v err=%v at 10 minutes from the read's start", admitted, err)
	}
}

// TestFillMarksTheHoldItSet covers the job stop: a rate limit whose hold
// the fill set at the proof boundary carries ErrWorkspaceHeld, so the stop
// sets no second hold; without a hold setter it carries none, so the stop
// still holds the workspace.
func TestFillMarksTheHoldItSet(t *testing.T) {
	for _, withSetter := range []bool{true, false} {
		f := newFillFixture(t)
		f.prover.answerWith(failWith(github.RateLimitedError(statusBase.Add(time.Hour), errors.New("rate limit"))))
		signal := f.record()
		work := f.fillWork()
		if withSetter {
			work.HoldRateLimit = func(error) {}
		}
		err := work.ProcessSignal(f.ctx, SignalRequest{Signal: signal, Environment: f.environment, Repositories: f.repos})
		if !errors.Is(err, ErrRateLimited) || errors.Is(err, ErrWorkspaceHeld) != withSetter {
			t.Fatalf("setter=%v err=%v, want rate limited and marked held %v", withSetter, err, withSetter)
		}
		if retryAt, ok := github.RateLimitRetryAt(err); !ok || !retryAt.Equal(statusBase.Add(time.Hour)) {
			t.Fatalf("retry time %v ok=%v", retryAt, ok)
		}
	}
}
