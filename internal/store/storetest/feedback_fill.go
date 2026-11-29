package storetest

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// feedbackFillState is everything a fill may touch, read back whole: every
// stored answer, running version, and deploy of the environment.
type feedbackFillState struct {
	resolutions map[string]store.FeedbackResolution
	running     []store.FeedbackRunningVersion
	deploys     []store.FeedbackDeploy
}

func readFeedbackFillState(t *testing.T, x Fixture, environmentID string) feedbackFillState {
	t.Helper()
	inputs, err := x.Backend.ReadFeedbackInputs(x.Context, []string{environmentID})
	requireOK(t, err)
	state := feedbackFillState{resolutions: map[string]store.FeedbackResolution{}, running: inputs.Running[environmentID], deploys: inputs.Deploys[environmentID]}
	for _, resolution := range inputs.Resolutions {
		state.resolutions[resolution.Service] = resolution
	}
	return state
}

// requireFeedbackFillChange proves that between before and after exactly
// the named service's GitHub repository changed, to slug, and that every
// other field of every row stayed the same.
func requireFeedbackFillChange(t *testing.T, before, after feedbackFillState, service, slug string) {
	t.Helper()
	want := map[string]store.FeedbackResolution{}
	for name, resolution := range before.resolutions {
		if name == service {
			resolution.ResolvedGitHubRepository = slug
		}
		want[name] = resolution
	}
	if len(after.resolutions) != len(want) {
		t.Fatalf("resolutions after=%+v, want %+v", after.resolutions, want)
	}
	for name, resolution := range want {
		got, ok := after.resolutions[name]
		if !ok || got.FeedbackVersionRef != resolution.FeedbackVersionRef || got.ResolvedRepository != resolution.ResolvedRepository ||
			got.ResolvedGitHubRepository != resolution.ResolvedGitHubRepository || got.ResolvedCommit != resolution.ResolvedCommit ||
			got.Reason != resolution.Reason || !got.AttemptedAt.Equal(resolution.AttemptedAt) || !got.NextAttemptAt.Equal(resolution.NextAttemptAt) {
			t.Fatalf("resolution %s after=%+v, want %+v", name, got, resolution)
		}
	}
	if fmt.Sprint(after.running) != fmt.Sprint(before.running) {
		t.Fatalf("running after=%+v, want %+v", after.running, before.running)
	}
	if len(after.deploys) != len(before.deploys) {
		t.Fatalf("deploys after=%+v, want %+v", after.deploys, before.deploys)
	}
	for i := range before.deploys {
		a, b := after.deploys[i], before.deploys[i]
		stopChanged := (a.StoppedAt == nil) != (b.StoppedAt == nil) || (a.StoppedAt != nil && !a.StoppedAt.Equal(*b.StoppedAt))
		stopOriginChanged := (a.StopOrigin == nil) != (b.StopOrigin == nil) || (a.StopOrigin != nil && *a.StopOrigin != *b.StopOrigin)
		if a.ID != b.ID || a.Service != b.Service || a.FeedbackVersion != b.FeedbackVersion || a.Resolved != b.Resolved || !a.DeployedAt.Equal(b.DeployedAt) || a.Origin != b.Origin || stopChanged || stopOriginChanged {
			t.Fatalf("deploy %d after=%+v, want %+v", i, a, b)
		}
	}
}

// runFeedbackFill proves the guarded GitHub repository fill of a resolved
// version (component-production-feedback invariant 8;
// component-feedback-reports invariant 13): it stores the repository in
// lower case only where the stored commit equals the commit read and no
// repository is stored, a second fill changes nothing, and it never
// touches any other field of any row, an unresolved or absent version, or
// another workspace.
func runFeedbackFill(t *testing.T, x Fixture) {
	environment := newFeedbackEnvironment(t, x, "Production", "watcher")
	environment.send(t, 0, feedbackService("api", "abc1234"), feedbackService("web", "abc1234"), feedbackService("db", "abc1234"), feedbackService("job", "abc1234"))
	commit, other := feedbackCommit("abc1234"), feedbackCommit("def5678")
	legacy, filled := feedbackRef(environment.id, "api", "abc1234"), feedbackRef(environment.id, "web", "abc1234")
	unresolved, absent := feedbackRef(environment.id, "db", "abc1234"), feedbackRef(environment.id, "worker", "abc1234")
	stranger := feedbackRef(environment.id, "job", "abc1234")
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: legacy, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(time.Second)}))
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: filled, ResolvedRepository: "app", ResolvedGitHubRepository: "acme/first", ResolvedCommit: commit, AttemptedAt: feedbackTime(time.Second)}))
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: unresolved, Reason: "forge_status", AttemptedAt: feedbackTime(time.Second)}))
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: stranger, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(time.Second)}))
	fill := func(ref store.FeedbackVersionRef, commit, slug string) bool {
		t.Helper()
		wrote, err := x.Backend.FillFeedbackGitHubRepository(x.Context, ref, commit, slug)
		requireOK(t, err)
		return wrote
	}

	// A commit that differs, an unresolved version, an absent version, and
	// a version that holds a repository write nothing.
	before := readFeedbackFillState(t, x, environment.id)
	if fill(legacy, other, "acme/app") || fill(unresolved, commit, "acme/app") || fill(absent, commit, "acme/app") || fill(filled, commit, "acme/second") {
		t.Fatal("a fill without an eligible stored answer wrote")
	}
	requireFeedbackFillChange(t, before, readFeedbackFillState(t, x, environment.id), "", "")

	// Refused input reads and writes nothing.
	for name, bad := range map[string]func() error{
		"short commit": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, legacy, "abc1234", "acme/app")
			return err
		},
		"upper-case commit": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, legacy, "ABC1234"+commit[7:], "acme/app")
			return err
		},
		"no slug": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, legacy, commit, "")
			return err
		},
		"three-part slug": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, legacy, commit, "acme/app/x")
			return err
		},
		"quoted slug": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, legacy, commit, `"acme/app"`)
			return err
		},
		"no environment": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, feedbackRef("", "api", "abc1234"), commit, "acme/app")
			return err
		},
		"no service": func() error {
			_, err := x.Backend.FillFeedbackGitHubRepository(x.Context, feedbackRef(environment.id, "", "abc1234"), commit, "acme/app")
			return err
		},
		"admission no commit": func() error {
			_, err := x.Backend.AdmitFeedbackFill(x.Context, legacy, "", feedbackTime(0))
			return err
		},
	} {
		if err := bad(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	requireFeedbackFillChange(t, before, readFeedbackFillState(t, x, environment.id), "", "")

	// The fill stores the canonical lower-case slug and nothing else.
	if !fill(legacy, commit, "Acme/App") {
		t.Fatal("the fill of a resolved version with no GitHub repository wrote nothing")
	}
	afterFill := readFeedbackFillState(t, x, environment.id)
	requireFeedbackFillChange(t, before, afterFill, "api", "acme/app")

	// A second fill, with the same or another slug, changes nothing.
	if fill(legacy, commit, "acme/app") || fill(legacy, commit, "acme/other") {
		t.Fatal("a second fill wrote")
	}
	requireFeedbackFillChange(t, afterFill, readFeedbackFillState(t, x, environment.id), "", "")

	// A later resolution never replaces the filled repository.
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: legacy, ResolvedRepository: "app", ResolvedGitHubRepository: "acme/later", ResolvedCommit: commit, AttemptedAt: feedbackTime(time.Hour)}))
	requireFeedbackFillChange(t, afterFill, readFeedbackFillState(t, x, environment.id), "", "")

	// Another workspace's identical version is never filled from ours, and
	// our fill never reaches theirs.
	y := feedbackOtherWorkspace(t, x)
	theirs := newFeedbackEnvironment(t, y, "Production", "watcher")
	theirs.send(t, 0, feedbackService("job", "abc1234"))
	theirRef := feedbackRef(theirs.id, "job", "abc1234")
	requireOK(t, y.Backend.RecordFeedbackResolution(y.Context, store.FeedbackResolution{FeedbackVersionRef: theirRef, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(time.Second)}))
	if wrote, err := x.Backend.FillFeedbackGitHubRepository(x.Context, theirRef, commit, "acme/app"); err != nil || wrote {
		t.Fatalf("a fill of another workspace's version wrote=%v err=%v", wrote, err)
	}
	theirBefore := readFeedbackFillState(t, y, theirs.id)
	if theirBefore.resolutions["job"].ResolvedGitHubRepository != "" {
		t.Fatalf("their resolution=%+v, want no GitHub repository", theirBefore.resolutions["job"])
	}
	ourBefore := readFeedbackFillState(t, x, environment.id)
	if wrote, err := y.Backend.FillFeedbackGitHubRepository(y.Context, theirRef, commit, "acme/theirs"); err != nil || !wrote {
		t.Fatalf("their fill wrote=%v err=%v", wrote, err)
	}
	requireFeedbackFillChange(t, theirBefore, readFeedbackFillState(t, y, theirs.id), "job", "acme/theirs")
	requireFeedbackFillChange(t, ourBefore, readFeedbackFillState(t, x, environment.id), "", "")
	if got := readFeedbackFillState(t, x, environment.id).resolutions["job"]; got.ResolvedGitHubRepository != "" {
		t.Fatalf("our job resolution=%+v, want no GitHub repository", got)
	}
}

// feedbackOtherWorkspace returns a fixture for a second, configured
// workspace on the same backend.
func feedbackOtherWorkspace(t *testing.T, x Fixture) Fixture {
	t.Helper()
	other := x.Workspace + "-fill"
	y := x
	y.Workspace, y.Context = other, store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), other)
	_, err := x.Backend.BootstrapWorkspaceConfig(y.Context, &config.Config{Workspace: other, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}})
	requireOK(t, err)
	return y
}

// runFeedbackFillAdmission proves the fill's admission rules on every
// backend (component-production-feedback invariants 8 and 28): one attempt
// per version in 10 minutes, admitted again at exactly 10 minutes; no
// attempt before a retry time GitHub stated, admitted at exactly that
// time; the later retry time kept; a retry time never counted against the
// 60 a minute; an attempt counted like any other request; an allowance
// refusal that records nothing and leaves the version eligible; a version
// that is not resolved to the commit, or that holds a GitHub repository,
// never admitted; and reserved keys that no comparison, branch, or report
// read can reach.
func runFeedbackFillAdmission(t *testing.T, x Fixture) {
	environment := newFeedbackEnvironment(t, x, "Production", "watcher")
	environment.send(t, 0, feedbackService("api", "abc1234"), feedbackService("web", "abc1234"), feedbackService("db", "abc1234"))
	commit := feedbackCommit("abc1234")
	ref, second, unresolved := feedbackRef(environment.id, "api", "abc1234"), feedbackRef(environment.id, "web", "abc1234"), feedbackRef(environment.id, "db", "abc1234")
	for _, r := range []store.FeedbackVersionRef{ref, second} {
		requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: r, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(0)}))
	}
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: unresolved, Reason: "no_match", AttemptedAt: feedbackTime(0)}))
	admit := func(r store.FeedbackVersionRef, c string, at time.Time) bool {
		t.Helper()
		admitted, err := x.Backend.AdmitFeedbackFill(x.Context, r, c, at)
		requireOK(t, err)
		return admitted
	}
	start := feedbackTime(time.Hour)
	// An admission records its own time: the caller's time plus the real
	// time the call waited for the workspace's admission lock, as the
	// comparison admission does. A boundary measured from the caller's time
	// of an earlier attempt therefore keeps slack for that wait.
	// FeedbackFillAdmissible's own boundaries are exact (store unit tests).
	const slack = time.Second

	// Not resolved to this commit: nothing is admitted or charged.
	if admit(unresolved, commit, start) || admit(ref, feedbackCommit("def"), start) || admit(feedbackRef(environment.id, "worker", "abc1234"), commit, start) {
		t.Fatal("a fill was admitted for a version not resolved to the commit")
	}
	// The 10-minute limit, from the attempt's admission time.
	if !admit(ref, commit, start) {
		t.Fatal("the first fill attempt was refused")
	}
	if admit(ref, commit, start) || admit(ref, commit, start.Add(store.FeedbackResolutionRetry-slack)) {
		t.Fatal("a fill attempt inside 10 minutes of the last was admitted")
	}
	if !admit(ref, commit, start.Add(store.FeedbackResolutionRetry+slack)) {
		t.Fatal("a fill attempt 10 minutes after the last was refused")
	}
	// GitHub's retry time, and the later time kept. The retry time is
	// GitHub's own, so an admission at exactly that time is admitted.
	retryAt := start.Add(store.FeedbackResolutionRetry + 25*time.Minute)
	requireOK(t, x.Backend.RecordFeedbackFillRetry(x.Context, ref, retryAt))
	requireOK(t, x.Backend.RecordFeedbackFillRetry(x.Context, ref, start.Add(store.FeedbackResolutionRetry+15*time.Minute)))
	if admit(ref, commit, start.Add(2*store.FeedbackResolutionRetry)) || admit(ref, commit, retryAt.Add(-slack)) {
		t.Fatal("a fill attempt before GitHub's retry time was admitted")
	}
	if !admit(ref, commit, retryAt) {
		t.Fatal("a fill attempt exactly at GitHub's retry time was refused")
	}
	// A lapsed retry time no longer holds: the next attempt waits only for
	// the 10 minutes.
	if admit(ref, commit, retryAt.Add(store.FeedbackResolutionRetry-slack)) || !admit(ref, commit, retryAt.Add(store.FeedbackResolutionRetry+slack)) {
		t.Fatal("the 10-minute limit after a lapsed retry time did not hold")
	}
	// Refused input records nothing.
	if err := x.Backend.RecordFeedbackFillRetry(x.Context, feedbackRef("", "api", "abc1234"), retryAt); err == nil {
		t.Fatal("a retry time without an environment was recorded")
	}
	if err := x.Backend.RecordFeedbackFillRetry(x.Context, ref, time.Time{}); err == nil {
		t.Fatal("a zero retry time was recorded")
	}

	// The allowance: a retry time far ahead spends nothing, a fill attempt
	// spends one request, and a refusal records nothing.
	base := feedbackTime(24 * time.Hour)
	requireOK(t, x.Backend.RecordFeedbackFillRetry(x.Context, second, base.Add(30*time.Second)))
	keys := make([]store.FeedbackComparisonKey, 70)
	for i := range keys {
		keys[i] = store.FeedbackComparisonKey{Repository: "acme/app", Base: feedbackCommit(fmt.Sprintf("%02x", i)), Head: commit}
	}
	admitted, err := x.Backend.AdmitFeedbackComparisons(x.Context, keys[:59], base, 0)
	requireOK(t, err)
	if len(admitted) != 59 {
		t.Fatalf("comparisons admitted=%d, want 59 beside a retry time that is no request", len(admitted))
	}
	fillAt := base.Add(time.Second)
	if !admit(ref, commit, fillAt) {
		t.Fatal("a fill attempt with one request left was refused")
	}
	if admitted, err = x.Backend.AdmitFeedbackComparisons(x.Context, keys[59:], fillAt, 0); err != nil || len(admitted) != 0 {
		t.Fatalf("comparisons admitted=%v err=%v after the fill took the last request", admitted, err)
	}
	// The second version's retry time passed and nothing is left: the
	// refusal starts no 10 minutes, and once the minute passes the version
	// is admitted.
	if admit(second, commit, base.Add(31*time.Second)) {
		t.Fatal("a fill attempt past the allowance was admitted")
	}
	if !admit(second, commit, base.Add(time.Minute+time.Second)) {
		t.Fatal("a version refused for the allowance stayed refused after the minute")
	}

	// A version that gains its GitHub repository is never admitted again.
	if wrote, err := x.Backend.FillFeedbackGitHubRepository(x.Context, ref, commit, "acme/app"); err != nil || !wrote {
		t.Fatalf("fill wrote=%v err=%v", wrote, err)
	}
	if admit(ref, commit, base.Add(time.Hour)) {
		t.Fatal("a version that holds its GitHub repository was admitted")
	}

	// The reserved keys are no request of any other kind: the comparison
	// admission never admits, counts, or records them.
	attemptKey, retryKey := store.FeedbackFillKeys(second)
	reserved := []store.FeedbackComparisonKey{attemptKey, retryKey, {Repository: "~other", Head: "main"}}
	if admitted, err := x.Backend.AdmitFeedbackComparisons(x.Context, reserved, base.Add(2*time.Hour), 0); err != nil || len(admitted) != 0 {
		t.Fatalf("reserved keys admitted=%v err=%v", admitted, err)
	}
	if got := store.NormalizeFeedbackComparisonKeys(reserved); len(got) != 0 {
		t.Fatalf("reserved keys normalized=%v, want none", got)
	}
	if attemptKey.Repository == retryKey.Repository || store.FeedbackRepositorySlug(attemptKey.Repository) != "" || store.FeedbackRepositorySlug(retryKey.Repository) != "" {
		t.Fatalf("reserved keys %v and %v collide or read as a GitHub repository", attemptKey, retryKey)
	}
	if len(attemptKey.Base) > 64 || len(attemptKey.Head) > 255 {
		t.Fatalf("reserved key %v does not fit the admission columns", attemptKey)
	}
	// An admission at the same time admits all 60 comparisons again after
	// the window, so the reserved attempt rows left nothing behind that
	// counts.
	if admitted, err := x.Backend.AdmitFeedbackComparisons(x.Context, keys[:60], base.Add(3*time.Hour), 0); err != nil || len(admitted) != 60 {
		t.Fatalf("comparisons admitted=%d err=%v, want the full allowance", len(admitted), err)
	}

	// Another workspace's attempt spends none of ours.
	y := feedbackOtherWorkspace(t, x)
	theirs := newFeedbackEnvironment(t, y, "Production", "watcher")
	theirs.send(t, 0, feedbackService("api", "abc1234"))
	theirRef := feedbackRef(theirs.id, "api", "abc1234")
	requireOK(t, y.Backend.RecordFeedbackResolution(y.Context, store.FeedbackResolution{FeedbackVersionRef: theirRef, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(0)}))
	if admitted, err := y.Backend.AdmitFeedbackFill(y.Context, theirRef, commit, base.Add(4*time.Hour)); err != nil || !admitted {
		t.Fatalf("their fill admitted=%v err=%v", admitted, err)
	}
	if admitted, err := x.Backend.AdmitFeedbackFill(x.Context, theirRef, commit, base.Add(4*time.Hour)); err != nil || admitted {
		t.Fatalf("our admission of their version=%v err=%v", admitted, err)
	}
}

// runFeedbackFillConcurrent proves that concurrent jobs for one version
// spend exactly one attempt, and that concurrent fills with different slugs
// write exactly one repository and replace none.
func runFeedbackFillConcurrent(t *testing.T, x Fixture) {
	environment := newFeedbackEnvironment(t, x, "Production", "watcher")
	environment.send(t, 0, feedbackService("api", "abc1234"))
	commit := feedbackCommit("abc1234")
	ref := feedbackRef(environment.id, "api", "abc1234")
	requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: ref, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(0)}))
	const workers = 8
	// run calls fn from every worker at once, retrying a retryable
	// backend conflict, and returns each worker's answer.
	run := func(fn func(i int) (bool, error)) []bool {
		var wg sync.WaitGroup
		answers := make([]bool, workers)
		failures := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for attempt := 0; ; attempt++ {
					answer, err := fn(i)
					if errors.Is(err, store.ErrRetryable) && attempt < 20 {
						continue
					}
					if err != nil {
						failures <- err
						return
					}
					answers[i] = answer
					return
				}
			}()
		}
		wg.Wait()
		close(failures)
		for err := range failures {
			t.Fatal(err)
		}
		return answers
	}
	admitted := run(func(int) (bool, error) {
		return x.Backend.AdmitFeedbackFill(x.Context, ref, commit, feedbackTime(time.Hour))
	})
	if n := len(slices.DeleteFunc(admitted, func(ok bool) bool { return !ok })); n != 1 {
		t.Fatalf("%d concurrent fill attempts were admitted for one version, want exactly one", n)
	}
	wrote := run(func(i int) (bool, error) {
		return x.Backend.FillFeedbackGitHubRepository(x.Context, ref, commit, fmt.Sprintf("acme/app%d", i))
	})
	winner := -1
	for i, ok := range wrote {
		if ok {
			if winner >= 0 {
				t.Fatalf("fills %d and %d both wrote", winner, i)
			}
			winner = i
		}
	}
	if winner < 0 {
		t.Fatal("no concurrent fill wrote")
	}
	if got := readFeedbackFillState(t, x, environment.id).resolutions["api"]; got.ResolvedGitHubRepository != fmt.Sprintf("acme/app%d", winner) {
		t.Fatalf("stored repository=%q, want the one fill that wrote, acme/app%d", got.ResolvedGitHubRepository, winner)
	}
}

// runFeedbackFillContended is the contended admission of review round 3:
// one fill admission holds the workspace's admission lock while a second
// one, asked at the same time, waits for it. The waiting admission records
// the time it could start, its caller's time plus the wait, as the
// comparison admission does. So the version's 10-minute limit and the
// workspace's minute allowance both run from that later time
// (component-production-feedback invariants 8 and 28).
func runFeedbackFillContended(t *testing.T, x Fixture) {
	environment := newFeedbackEnvironment(t, x, "Production", "watcher")
	environment.send(t, 0, feedbackService("api", "abc1234"), feedbackService("web", "abc1234"))
	commit := feedbackCommit("abc1234")
	ref, holder := feedbackRef(environment.id, "api", "abc1234"), feedbackRef(environment.id, "web", "abc1234")
	for _, r := range []store.FeedbackVersionRef{ref, holder} {
		requireOK(t, x.Backend.RecordFeedbackResolution(x.Context, store.FeedbackResolution{FeedbackVersionRef: r, ResolvedRepository: "app", ResolvedCommit: commit, AttemptedAt: feedbackTime(0)}))
	}
	start := feedbackTime(time.Hour)
	const wait = 2 * time.Second
	entered, release := make(chan struct{}), make(chan struct{})
	holding := store.WithFeedbackFillLockHeldForTest(x.Context, func() {
		close(entered)
		<-release
	})
	type result struct {
		admitted bool
		took     time.Duration
		err      error
	}
	held, waited := make(chan result, 1), make(chan result, 1)
	go func() {
		admitted, err := x.Backend.AdmitFeedbackFill(holding, holder, commit, start)
		held <- result{admitted: admitted, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the holding admission never took the lock")
	}
	go func() {
		began := time.Now()
		admitted, err := x.Backend.AdmitFeedbackFill(x.Context, ref, commit, start)
		waited <- result{admitted: admitted, took: time.Since(began), err: err}
	}()
	time.Sleep(wait)
	close(release)
	first, second := <-held, <-waited
	requireOK(t, first.err)
	requireOK(t, second.err)
	if !first.admitted || !second.admitted {
		t.Fatalf("admitted holder=%v waiter=%v, want both", first.admitted, second.admitted)
	}
	if second.took < wait {
		t.Fatalf("the waiting admission took %v, want at least the %v the lock was held", second.took, wait)
	}
	// The minute allowance: half the wait past a minute after start, the
	// holder's attempt (recorded at start) has left the window, and the
	// waiter's attempt (recorded at start plus the wait) still counts, so
	// 59 of 60 comparisons are admitted. An attempt recorded at its
	// caller's time would leave 60.
	keys := make([]store.FeedbackComparisonKey, store.FeedbackComparisonsPerMinute)
	for i := range keys {
		keys[i] = store.FeedbackComparisonKey{Repository: "acme/app", Base: feedbackCommit(fmt.Sprintf("c%02x", i)), Head: commit}
	}
	admitted, err := x.Backend.AdmitFeedbackComparisons(x.Context, keys, start.Add(time.Minute+wait/2), 0)
	requireOK(t, err)
	if len(admitted) != store.FeedbackComparisonsPerMinute-1 {
		t.Fatalf("comparisons admitted=%d, want %d beside the waiting attempt, which counts from when it could start", len(admitted), store.FeedbackComparisonsPerMinute-1)
	}
	// The 10-minute limit: half the wait past 10 minutes after start is
	// still inside 10 minutes of the waiter's attempt, and the whole wait
	// the call took past them is not.
	if again, err := x.Backend.AdmitFeedbackFill(x.Context, ref, commit, start.Add(store.FeedbackResolutionRetry+wait/2)); err != nil || again {
		t.Fatalf("admitted=%v err=%v inside 10 minutes of the waiting attempt's admission time", again, err)
	}
	if again, err := x.Backend.AdmitFeedbackFill(x.Context, ref, commit, start.Add(store.FeedbackResolutionRetry+second.took)); err != nil || !again {
		t.Fatalf("admitted=%v err=%v 10 minutes after the waiting attempt's admission time", again, err)
	}
}
