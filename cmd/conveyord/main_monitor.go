package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// monitorPoller runs repository-monitor polls when they are triggered: once
// at daemon start, for a push delivery to a monitored base branch, for a
// check or status delivery on a monitored base branch, and from the timed
// GitHub fallback of a workspace without webhook delivery. No fixed loop
// schedules them (component-runtime, Start-up checks and
// background loops; component-monitor-drift, Forge observation;
// req-quiet-idle-runtime AC-3.1, AC-3.5).
type monitorPoller struct {
	Store      store.Backend
	Dispatcher *dispatch.Dispatcher
	Service    *monitor.Service
	// Config reads the workspace bound to the context.
	Config func(context.Context) (*config.Config, error)
	// Runner resolves the workspace App's REST runner for a repository;
	// nil uses the workspace App installation identity.
	Runner func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error)
	// Sleep waits between poll attempts; nil waits on a timer.
	Sleep func(context.Context, time.Duration) error
	// Now reads the clock of the shared check reads; nil uses the real clock.
	Now func() time.Time
	// Timer starts the one-shot timer of a shared check read and returns its
	// channel and its stop function; nil uses a real timer.
	Timer func(time.Duration) (<-chan time.Time, func())

	// checkReads joins check reports so that a burst costs one read.
	checkReads checkReads
}

// Settings reports whether the workspace's monitor is enabled and its poll
// interval.
func (p *monitorPoller) Settings(ctx context.Context, workspace string) (bool, time.Duration, error) {
	current, err := p.Config(store.WithWorkspace(ctx, workspace))
	if err != nil {
		return false, 0, err
	}
	return current.Monitor.Enabled, current.Monitor.PollInterval, nil
}

// PollWorkspace polls every monitored repository of an enabled monitor once,
// for the timed GitHub fallback. The first rate-limited GitHub answer ends
// the sweep without a retry and is returned with its category and GitHub's
// reset time, so the fallback pauses the workspace until that reset
// (component-runtime, Timed GitHub fallback). Other failures are collected
// and the sweep continues.
func (p *monitorPoller) PollWorkspace(ctx context.Context, workspace string) error {
	workspaceCtx := store.WithWorkspace(ctx, workspace)
	current, err := p.Config(workspaceCtx)
	if err != nil {
		return err
	}
	if !current.Monitor.Enabled {
		return nil
	}
	var failures []string
	for _, repositoryName := range current.Monitor.Repositories {
		pollErr := p.pollRepository(workspaceCtx, workspace, current, repositoryName, true)
		if pollErr == nil {
			continue
		}
		if refused := store.WorkspaceWorkRefusal(workspaceCtx); refused != nil {
			return refused
		}
		if _, limited := githubtrigger.RateLimitRetryAt(pollErr); limited {
			return fmt.Errorf("monitor poll: %s: %w", strings.Join(append(failures, repositoryName), "; "), pollErr)
		}
		failures = append(failures, fmt.Sprintf("%s: %v", repositoryName, pollErr))
	}
	if len(failures) > 0 {
		return fmt.Errorf("monitor poll: %s", strings.Join(failures, "; "))
	}
	return nil
}

// PushedRef applies a push delivery: a push to refs/heads/<base> of a
// monitored repository polls that repository once; any other push does
// nothing (component-monitor-drift, Forge observation).
func (p *monitorPoller) PushedRef(ctx context.Context, githubRepo, ref string) error {
	return p.pollForBranches(ctx, githubRepo, func(base string) bool { return ref == "refs/heads/"+base })
}

// ChecksCompleted applies a completed check or a status delivery: one whose
// branches include the base of a monitored repository joins the next shared
// read of that repository and returns that read's result; any other does
// nothing. The push's own poll runs while the merge commit's checks are
// unfinished, so this is the poll that reads their result. One test run
// finishes many checks, and a read for each of them spends the hourly request
// limit of GitHub.
func (p *monitorPoller) ChecksCompleted(ctx context.Context, githubRepo string, branches []string) error {
	current, err := p.Config(ctx)
	if err != nil {
		return err
	}
	repositoryName, base, ok := monitoredFor(current, githubRepo, func(base string) bool { return slices.Contains(branches, base) })
	if !ok {
		return nil
	}
	return p.joinCheckRead(ctx, newCheckReadKey(ctx, repositoryName, githubRepo, base), githubtrigger.FailedCheckReported(ctx))
}

// pollForBranches polls the monitored repository named by githubRepo once when
// matches accepts its configured base branch.
func (p *monitorPoller) pollForBranches(ctx context.Context, githubRepo string, matches func(base string) bool) error {
	workspace, _ := store.WorkspaceFromContext(ctx)
	current, err := p.Config(ctx)
	if err != nil {
		return err
	}
	repositoryName, _, ok := monitoredFor(current, githubRepo, matches)
	if !ok {
		return nil
	}
	return p.pollRepository(ctx, workspace, current, repositoryName, false)
}

// monitoredFor names the monitored repository of githubRepo and its base branch
// when the monitor is on and matches accepts that branch.
func monitoredFor(current *config.Config, githubRepo string, matches func(base string) bool) (repositoryName, base string, ok bool) {
	if !current.Monitor.Enabled {
		return "", "", false
	}
	for _, name := range current.Monitor.Repositories {
		repository, known := current.Repo(name)
		if !known || repository.GitHub == "" || !strings.EqualFold(repository.GitHub, githubRepo) {
			continue
		}
		base = monitoredBase(repository)
		return name, base, matches(base)
	}
	return "", "", false
}

// monitoredBase is a repository's configured base branch.
func monitoredBase(repository config.Repo) string {
	if repository.Base == "" {
		return "main"
	}
	return repository.Base
}

// pollRepository is one poll of one monitored repository, as the removed
// five-second loop ran it. A timed poll stops at a rate-limited answer
// instead of retrying it; a push delivery's poll keeps the bounded retries. A
// GitHub request that the stored state refuses ends the piece of work that the
// poll belongs to, so no failure of GitHub is recorded.
func (p *monitorPoller) pollRepository(workspaceCtx context.Context, workspaceID string, current *config.Config, repositoryName string, timed bool) error {
	st, d := p.Store, p.Dispatcher
	repository, ok := current.Repo(repositoryName)
	if !ok || repository.GitHub == "" {
		// Configuration a retry cannot fix: recorded, not retried.
		_ = p.Service.Store.RecordMonitorFailure(workspaceCtx, repositoryName, "forge_response",
			"monitored repository requires a GitHub slug", time.Now().Add(current.Monitor.PollInterval))
		return nil
	}
	resolve := p.Runner
	if resolve == nil {
		resolve = func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error) {
			return workspaceMonitorGitHubRunner(ctx, st, workspace, slug, githubtrigger.DefaultAppClient)
		}
	}
	runGitHub, tokenErr := resolve(workspaceCtx, workspaceID, repository.GitHub)
	if githubtrigger.RequestRefused(tokenErr) != nil {
		return tokenErr
	}
	if tokenErr != nil {
		// Recorded as before, and returned so a push delivery is retried
		// and the timed fallback logs it (component-runtime, GitHub webhook
		// applier).
		_ = p.Service.Store.RecordMonitorFailure(workspaceCtx, repositoryName, string(githubtrigger.ErrorCategory(tokenErr)), tokenErr.Error(), time.Now().Add(current.Monitor.PollInterval))
		return fmt.Errorf("resolve GitHub runner for %s: %w", repository.GitHub, tokenErr)
	}
	tasks := &monitorTasks{st: st, repositoryName: repositoryName, githubSlug: repository.GitHub}
	source := monitor.GitHubSource{
		WorkspaceID: workspaceID, Repository: repositoryName, GitHubSlug: repository.GitHub, Base: monitoredBase(repository), Run: runGitHub,
		NewTaskResolver: tasks.load,
		ReconcileMerged: func(callCtx context.Context, taskID string, pr githubtrigger.PullRequest) (bool, error) {
			return d.ReconcileObservedPullRequest(callCtx, repositoryName, repository.GitHub, taskID, pr)
		},
	}
	bound := current.Monitor.MergeDeferralBound
	monitorStore := p.Service.Store
	source.MergeCommitState = func(ctx context.Context, repository, commitSHA string, committedAt time.Time) (monitor.MergeState, string, error) {
		return monitorStore.MonitorMergeCommitState(ctx, repository, commitSHA, committedAt, time.Now().UTC(), bound)
	}
	source.RecordedMerge = tasks.recordedMerge(source.MergeCommitState)
	source.OnSuppressed = func(ctx context.Context, payload map[string]any) error {
		return p.Service.Store.AuditMonitor(ctx, "monitor.suppressed", payload)
	}
	source.OnWindowFallback = func(ctx context.Context, payload map[string]any) error {
		return p.Service.Store.AuditMonitor(ctx, "monitor.window_fallback", payload)
	}
	source.LoadHints = func(ctx context.Context, revision string) (*monitor.HintContext, error) {
		return monitor.FetchGitHubHints(ctx, repository.GitHub, revision, runGitHub)
	}
	poller := monitor.Poller{
		Service: p.Service, Source: source, Repository: repositoryName, StartupWindow: current.Monitor.StartupWindow,
		RetryInitial: time.Second, RetryMaximum: 30 * time.Second, Sleep: p.sleep,
		StopOnRateLimit: timed,
	}
	return poller.Poll(workspaceCtx)
}

// sleep waits between attempts and ends early with the context.
func (p *monitorPoller) sleep(ctx context.Context, delay time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
