package main

import (
	"context"
	"errors"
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
	// Open reads whether the workspace may do background work now. A poll asks
	// it before each repository and before each GitHub request, a retry
	// included. Nil means that every workspace may.
	Open func(ctx context.Context, workspace string) (bool, error)
	// Runner resolves the workspace App's REST runner for a repository;
	// nil uses the workspace App installation identity.
	Runner func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error)
	// Sleep waits between poll attempts; nil waits on a timer.
	Sleep func(context.Context, time.Duration) error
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
// branches include the base of a monitored repository polls that repository
// once; any other does nothing. The push's own poll runs while the merge
// commit's checks are unfinished, so this is the poll that reads their result
// (component-runtime, GitHub webhooks; req-delivery-and-forge REQ-4). An error
// returns to the applier, which retries the delivery.
func (p *monitorPoller) ChecksCompleted(ctx context.Context, githubRepo string, branches []string) error {
	return p.pollForBranches(ctx, githubRepo, func(base string) bool { return slices.Contains(branches, base) })
}

// pollForBranches polls the monitored repository named by githubRepo once when
// matches accepts its configured base branch.
func (p *monitorPoller) pollForBranches(ctx context.Context, githubRepo string, matches func(base string) bool) error {
	workspace, _ := store.WorkspaceFromContext(ctx)
	current, err := p.Config(ctx)
	if err != nil {
		return err
	}
	if !current.Monitor.Enabled {
		return nil
	}
	for _, repositoryName := range current.Monitor.Repositories {
		repository, ok := current.Repo(repositoryName)
		if !ok || repository.GitHub == "" || !strings.EqualFold(repository.GitHub, githubRepo) {
			continue
		}
		if !matches(monitoredBase(repository)) {
			return nil
		}
		return p.pollRepository(ctx, workspace, current, repositoryName, false)
	}
	return nil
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
// workspace that stops during the poll ends it before the next GitHub request,
// with no error, because no retry is wanted. An unreadable workspace state ends
// it too, with an error, so the push or the next timed read polls again. Neither
// is a failure of GitHub, and an ended poll records none.
func (p *monitorPoller) pollRepository(workspaceCtx context.Context, workspaceID string, current *config.Config, repositoryName string, timed bool) error {
	if p.Open != nil {
		if open, err := p.Open(workspaceCtx, workspaceID); err != nil || !open {
			return err
		}
	}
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
	if tokenErr != nil {
		// Recorded as before, and returned so a push delivery is retried
		// and the timed fallback logs it (component-runtime, GitHub webhook
		// applier).
		_ = p.Service.Store.RecordMonitorFailure(workspaceCtx, repositoryName, string(githubtrigger.ErrorCategory(tokenErr)), tokenErr.Error(), time.Now().Add(current.Monitor.PollInterval))
		return fmt.Errorf("resolve GitHub runner for %s: %w", repository.GitHub, tokenErr)
	}
	workspaceCtx, stop := context.WithCancelCause(workspaceCtx)
	defer stop(nil)
	if p.Open != nil {
		request := runGitHub
		runGitHub = func(ctx context.Context, args ...string) ([]byte, error) {
			open, err := p.Open(ctx, workspaceID)
			if err == nil && open {
				return request(ctx, args...)
			}
			refusal := errMonitorStopped
			if err != nil {
				refusal = errMonitorStateRead
			}
			stop(refusal)
			return nil, refusal
		}
	}
	source := monitor.GitHubSource{
		WorkspaceID: workspaceID, Repository: repositoryName, GitHubSlug: repository.GitHub, Base: monitoredBase(repository), Run: runGitHub,
		NewTaskResolver: assignmentResolveTask(st, repositoryName, repository.GitHub),
		ReconcileMerged: func(callCtx context.Context, taskID string, pr githubtrigger.PullRequest) (bool, error) {
			return d.ReconcileObservedPullRequest(callCtx, repositoryName, repository.GitHub, taskID, pr)
		},
	}
	bound := current.Monitor.MergeDeferralBound
	monitorStore := p.Service.Store
	source.MergeCommitState = func(ctx context.Context, repository, commitSHA string, committedAt time.Time) (monitor.MergeState, string, error) {
		return monitorStore.MonitorMergeCommitState(ctx, repository, commitSHA, committedAt, time.Now().UTC(), bound)
	}
	source.OnSuppressed = func(ctx context.Context, payload map[string]any) error {
		return p.Service.Store.AuditMonitor(ctx, "monitor.suppressed", payload)
	}
	source.OnWindowFallback = func(ctx context.Context, payload map[string]any) error {
		return p.Service.Store.AuditMonitor(ctx, "monitor.window_fallback", payload)
	}
	source.LoadHints = func(ctx context.Context, revision string) (*monitor.HintContext, error) {
		return monitor.FetchGitHubHints(ctx, repository.GitHub, revision, runGitHub)
	}
	sleep := p.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, delay time.Duration) error {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		}
	}
	poller := monitor.Poller{
		Service: p.Service, Source: source, Repository: repositoryName, StartupWindow: current.Monitor.StartupWindow,
		RetryInitial: time.Second, RetryMaximum: 30 * time.Second, Sleep: sleep,
		StopOnRateLimit: timed,
	}
	err := dispatch.RunBackgroundWork(workspaceCtx, poller.Poll)
	switch cause := context.Cause(workspaceCtx); {
	case errors.Is(cause, errMonitorStopped):
		return nil
	case errors.Is(cause, errMonitorStateRead):
		return cause
	}
	return err
}

// The two refusals that end a poll. Neither holds text of the failed read.
var (
	errMonitorStopped   = errors.New("the workspace is archived, so its monitor poll stopped")
	errMonitorStateRead = errors.New("the state of the workspace could not be read")
)
