package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The review and GitHub issue publication handlers.

// A create command failure is ambiguous: GitHub may have accepted the issue
// before the acknowledgement was lost. Require two durable, exhaustive
// no-marker passes before authorizing exactly one new create attempt.
const githubIssueReconciliationMissesBeforeCreate = 2

func (w *githubIssuePublicationWorker) Work(ctx context.Context, job queue.Job) error {
	args, err := queue.DecodeArgs[queue.GitHubIssuePublicationArgs](job)
	if err != nil {
		return err
	}
	if !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		logForeignJob(job, args.WorkspaceID)
		return nil
	}
	ctx = store.WithActor(ctx, store.SystemActor(fmt.Sprintf("queue:github-issue-publication:%s", job.ID)))
	ctx = store.WithWorkspace(ctx, job.WorkspaceID)
	lifecycle, ok, err := w.dispatcher.Store.GetGitHubLifecycle(ctx, args.TaskID)
	if err != nil || !ok || lifecycle.State == core.GitHubPublicationPublished || lifecycle.State == core.GitHubPublicationSkipped {
		return err
	}
	// The setting is re-read before any forge call. An open publication ends
	// skipped with no create or edit, counting no attempt, while the setting
	// is off or when its plan was approved before the setting was last turned
	// on, so a row queued before a turn-off never publishes after a later
	// turn-on; an issue already published returned above unchanged
	// (req-delivery-and-forge AC-8.3, AC-8.4; component-git-delivery).
	cfg, configErr := w.dispatcher.currentConfig(ctx)
	skip := false
	if configErr == nil {
		since, on := cfg.IssuePublication.ApprovedSince()
		skip = !on
		if on {
			approved, exists, specErr := w.dispatcher.Store.GetLatestSpecVersion(ctx, lifecycle.TaskID)
			if specErr != nil {
				return w.failEarly(ctx, job, lifecycle, specErr, "read approved plan for issue publication setting")
			}
			skip = exists && approved.Approved && approved.Version == lifecycle.SpecVersion && approved.ApprovedAt.Before(since)
		}
	}
	if skip {
		lifecycle.State = core.GitHubPublicationSkipped
		lifecycle.Outcome = "skipped"
		lifecycle.ForgeErrorCategory = ""
		lifecycle.LastError = ""
		return w.dispatcher.updateGitHubLifecycle(ctx, lifecycle)
	}
	lifecycle.Attempts++
	lifecycle.State = core.GitHubPublicationRetrying
	lifecycle.ForgeErrorCategory = ""
	lifecycle.LastError = ""
	if err = w.dispatcher.updateGitHubLifecycle(ctx, lifecycle); err != nil {
		return err
	}
	task, err := w.dispatcher.Store.GetTask(ctx, lifecycle.TaskID)
	if err != nil {
		return w.failEarly(ctx, job, lifecycle, err, "load task for GitHub issue publication")
	}
	spec, exists, err := w.dispatcher.Store.GetLatestSpecVersion(ctx, task.ID)
	if err != nil || !exists || !spec.Approved || spec.Version != lifecycle.SpecVersion {
		if err == nil {
			err = fmt.Errorf("approved spec version %d unavailable for task %s", lifecycle.SpecVersion, task.ID)
		}
		return w.failEarly(ctx, job, lifecycle, err, "validate approved GitHub issue intent")
	}
	var result github.IssuePublicationResult
	publishErr := configErr
	if publishErr == nil {
		configuredRepo, repoExists := cfg.Repo(task.Repo)
		if !repoExists || configuredRepo.GitHub == "" || configuredRepo.GitHub != lifecycle.Repository {
			publishErr = fmt.Errorf("GitHub lifecycle repository %q does not match configured task repository", lifecycle.Repository)
		}
	}
	if publishErr == nil {
		allowCreate := lifecycle.CreateState == core.GitHubCreateNotStarted ||
			(lifecycle.CreateState == core.GitHubCreateReconciling &&
				lifecycle.ReconcileMisses >= githubIssueReconciliationMissesBeforeCreate)
		result, publishErr = w.dispatcher.PublishIssue(ctx, github.IssuePublication{
			Repo: lifecycle.Repository, TaskID: task.ID, Title: task.Title,
			ApprovedSpec: spec.Content, SpecVersion: spec.Version,
			SourceIssueNumber: lifecycle.SourceIssueNumber,
			AllowCreate:       allowCreate,
			BeforeCreate: func(createCtx context.Context) error {
				lifecycle.CreateState = core.GitHubCreateReconciling
				lifecycle.CreateAttempts++
				lifecycle.ReconcileMisses = 0
				return w.dispatcher.Store.UpdateGitHubLifecycle(createCtx, lifecycle)
			},
		})
	}
	if publishErr != nil {
		lifecycle.ForgeAuthorClass = core.ForgeAuthorWorkspace
		lifecycle.ForgeAuthorUserID = ""
		if errors.Is(publishErr, github.ErrIssueReconciliationPending) {
			lifecycle.ReconcileMisses++
		}
		lifecycle.ForgeErrorCategory = string(github.ErrorCategory(publishErr))
		lifecycle.LastError = publishErr.Error()
		if job.Attempt >= job.MaxAttempts {
			lifecycle.State = core.GitHubPublicationFailed
		}
		if updateErr := w.dispatcher.updateGitHubLifecycle(ctx, lifecycle); updateErr != nil {
			return fmt.Errorf("publish GitHub issue: %v; record retry: %w", publishErr, updateErr)
		}
		return publishErr
	}
	lifecycle.State = core.GitHubPublicationPublished
	lifecycle.ForgeAuthorClass = core.ForgeAuthorWorkspace
	lifecycle.ForgeAuthorUserID = ""
	lifecycle.CreateState = core.GitHubCreateConfirmed
	lifecycle.ReconcileMisses = 0
	lifecycle.IssueNumber = result.Number
	lifecycle.IssueURL = result.URL
	lifecycle.Outcome = "created"
	if result.Reused {
		lifecycle.Outcome = "reused"
	}
	lifecycle.LastError = ""
	lifecycle.ForgeErrorCategory = ""
	if err = w.dispatcher.updateGitHubLifecycle(ctx, lifecycle); err != nil {
		return err
	}
	return nil
}

// failEarly records an attempt that stopped before its forge call. The row
// keeps the error and becomes failed on the last queue attempt, so the
// bounded automatic re-enqueue finds it instead of a row left retrying
// (component-durable-queue, Handlers; req-bounded-automatic-recovery
// AC-4.1). The error is returned so the queue retries.
func (w *githubIssuePublicationWorker) failEarly(ctx context.Context, job queue.Job, lifecycle core.GitHubLifecycle, cause error, step string) error {
	lifecycle.LastError = cause.Error()
	if job.Attempt >= job.MaxAttempts {
		lifecycle.State = core.GitHubPublicationFailed
	}
	if updateErr := w.dispatcher.updateGitHubLifecycle(ctx, lifecycle); updateErr != nil {
		return fmt.Errorf("%s: %v; record retry: %w", step, cause, updateErr)
	}
	return cause
}

// Discarded is the GitHub issue publication discard handler, which the queue
// retries until it returns nil. An open row becomes failed with the reason and
// the bounded automatic re-enqueue owns it (req-bounded-automatic-recovery
// AC-4.1). A finished or failed row is left alone, so a repeat changes nothing.
func (w *githubIssuePublicationWorker) Discarded(ctx context.Context, job queue.Job, reason string) error {
	args, err := queue.DecodeArgs[queue.GitHubIssuePublicationArgs](job)
	if err != nil {
		log.Printf("queue job %s: discard: decode job: %v", job.ID, err)
		return nil
	}
	if !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		return nil
	}
	ctx = store.WithActor(ctx, store.SystemActor(fmt.Sprintf("queue:github-issue-publication:%s", job.ID)))
	ctx = store.WithWorkspace(ctx, job.WorkspaceID)
	lifecycle, ok, err := w.dispatcher.Store.GetGitHubLifecycle(ctx, args.TaskID)
	if err != nil || !ok {
		return err
	}
	switch lifecycle.State {
	case core.GitHubPublicationPublished, core.GitHubPublicationSkipped, core.GitHubPublicationFailed:
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	lifecycle.State = core.GitHubPublicationFailed
	lifecycle.LastError = reason
	return w.dispatcher.updateGitHubLifecycle(ctx, lifecycle)
}

func (w *reviewPublicationWorker) Work(ctx context.Context, job queue.Job) error {
	args, err := queue.DecodeArgs[queue.ReviewPublicationArgs](job)
	if err != nil {
		return err
	}
	if !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		logForeignJob(job, args.WorkspaceID)
		return nil
	}
	ctx = store.WithActor(ctx, store.SystemActor(fmt.Sprintf("queue:review-publication:%s", job.ID)))
	ctx = store.WithWorkspace(ctx, job.WorkspaceID)
	publication, err := w.dispatcher.Store.GetReviewPublication(ctx, args.ReviewWorkOrderID)
	if err != nil || (publication.State == core.ReviewPublicationPublished && publication.CommentID > 0) {
		return err
	}
	publication.Attempts++
	publication.State = core.ReviewPublicationRetrying
	publication.ForgeErrorCategory = ""
	publication.LastError = ""
	if err = w.dispatcher.updateReviewPublication(ctx, publication); err != nil {
		return err
	}
	task, err := w.dispatcher.Store.GetTask(ctx, publication.TaskID)
	if err != nil {
		return w.failEarly(ctx, job, publication, err, "load task for review publication")
	}
	cfg, err := w.dispatcher.currentConfig(ctx)
	if err != nil {
		return w.failEarly(ctx, job, publication, err, "load configuration for review publication")
	}
	repo, ok := cfg.Repo(task.Repo)
	if !ok || repo.GitHub == "" {
		return w.failEarly(ctx, job, publication, fmt.Errorf("GitHub repository is not configured for %s", task.Repo), "resolve review publication repository")
	}
	var bounceHistory []string
	// Without the events the round looks unfinished, and its pending status
	// would be posted as the final one.
	events, err := w.dispatcher.Store.ListCompactEvents(ctx, task.ID)
	if err != nil {
		return w.failEarly(ctx, job, publication, err, "load events for review publication")
	}
	for _, event := range events {
		if event.Kind != "pipeline.bounced" {
			continue
		}
		var item struct {
			Count      int    `json:"count"`
			ReasonCode string `json:"reason_code"`
		}
		if json.Unmarshal(event.Payload, &item) == nil {
			bounceHistory = append(bounceHistory, fmt.Sprintf("bounce %d: %s", item.Count, item.ReasonCode))
		}
	}
	taskLink := ""
	if task.GitHub != nil && task.GitHub.IssueURL != "" {
		taskLink = task.GitHub.IssueURL
	}
	if taskLink == "" && (strings.HasPrefix(task.Source, "http://") || strings.HasPrefix(task.Source, "https://")) {
		taskLink = task.Source
	} else if taskLink == "" {
		if source, ok := strings.CutPrefix(task.Source, "github:"); ok {
			if slug, number, found := strings.Cut(source, "#"); found && slug != "" && number != "" {
				taskLink = "https://github.com/" + slug + "/issues/" + number
			}
		}
	}
	history := reviewHistory(events)
	statusState := reviewRoundStatus(events, publication.ReviewRound, publication.Verdict)
	result, publishErr := w.dispatcher.PublishReview(ctx, github.ReviewPublication{
		Repo: repo.GitHub, Branch: task.Branch, TaskID: task.ID, TaskLink: taskLink,
		ReviewWorkOrderID: publication.ReviewWorkOrderID, Verdict: publication.Verdict,
		ReasonCode: publication.ReasonCode, Summary: publication.Summary, Feedback: publication.Feedback,
		ReviewedCommitSHA: publication.ReviewedCommitSHA, ReviewerModel: publication.ReviewerModel,
		ReviewerSession: publication.ReviewerSession, SameModelAsImplementer: publication.SameModelAsImplementer,
		ReviewRound: publication.ReviewRound, ReviewSeat: publication.ReviewSeat,
		RequiredModel: publication.RequiredModel, RequiredEffort: publication.RequiredEffort, ModelEnforcement: publication.ModelEnforcement,
		History:       history,
		BounceHistory: bounceHistory,
		StatusState:   statusState,
	})
	if publishErr == nil && result.CommentID <= 0 {
		publishErr = errors.New("publish review: required aggregate comment returned no comment ID")
	}
	if publishErr != nil {
		publication.ForgeAuthorClass = core.ForgeAuthorWorkspace
		publication.ForgeAuthorUserID = ""
		publication.ForgeErrorCategory = string(github.ErrorCategory(publishErr))
		publication.LastError = publishErr.Error()
		if job.Attempt >= job.MaxAttempts {
			publication.State = core.ReviewPublicationFailed
		}
		if updateErr := w.dispatcher.updateReviewPublication(ctx, publication); updateErr != nil {
			return fmt.Errorf("publish review: %v; record retry: %w", publishErr, updateErr)
		}
		return publishErr
	}
	publication.State = core.ReviewPublicationPublished
	publication.ForgeAuthorClass = core.ForgeAuthorWorkspace
	publication.ForgeAuthorUserID = ""
	publication.CheckRunID = result.CheckRunID
	publication.CommentID = result.CommentID
	publication.ReviewedCommitSHA = result.ReviewedCommitSHA
	publication.ForgeErrorCategory = ""
	publication.LastError = ""
	return w.dispatcher.updateReviewPublication(ctx, publication)
}

// failEarly records an attempt that stopped before its forge call. The row
// keeps the error and becomes failed on the last queue attempt, so the
// bounded automatic re-enqueue finds it instead of a row left retrying
// (component-durable-queue, Handlers; req-bounded-automatic-recovery
// AC-4.1). The error is returned so the queue retries.
func (w *reviewPublicationWorker) failEarly(ctx context.Context, job queue.Job, publication core.ReviewPublication, cause error, step string) error {
	publication.LastError = cause.Error()
	if job.Attempt >= job.MaxAttempts {
		publication.State = core.ReviewPublicationFailed
	}
	if updateErr := w.dispatcher.updateReviewPublication(ctx, publication); updateErr != nil {
		return fmt.Errorf("%s: %v; record retry: %w", step, cause, updateErr)
	}
	return cause
}

// Discarded is the review publication discard handler, which the queue retries
// until it returns nil. An open row becomes failed with the reason and the
// bounded automatic re-enqueue owns it (req-bounded-automatic-recovery AC-4.1).
// A published or failed row is left alone, so a repeat changes nothing.
func (w *reviewPublicationWorker) Discarded(ctx context.Context, job queue.Job, reason string) error {
	args, err := queue.DecodeArgs[queue.ReviewPublicationArgs](job)
	if err != nil {
		log.Printf("queue job %s: discard: decode job: %v", job.ID, err)
		return nil
	}
	if !queue.ArgsWorkspaceMatches(job, args.WorkspaceID) {
		return nil
	}
	ctx = store.WithActor(ctx, store.SystemActor(fmt.Sprintf("queue:review-publication:%s", job.ID)))
	ctx = store.WithWorkspace(ctx, job.WorkspaceID)
	publication, err := w.dispatcher.Store.GetReviewPublication(ctx, args.ReviewWorkOrderID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if publication.State == core.ReviewPublicationPublished || publication.State == core.ReviewPublicationFailed {
		return nil
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	publication.State = core.ReviewPublicationFailed
	publication.LastError = reason
	return w.dispatcher.updateReviewPublication(ctx, publication)
}

func reviewRoundStatus(events []core.Event, round int, seatVerdict string) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "review.round_completed" {
			continue
		}
		var result struct {
			Round   int    `json:"review_round"`
			Verdict string `json:"verdict"`
		}
		if json.Unmarshal(events[i].Payload, &result) != nil || result.Round != round {
			continue
		}
		if result.Verdict == "changes_requested" {
			return "failure"
		}
		return "success"
	}
	if round > 0 {
		return "pending"
	}
	if seatVerdict == "changes_requested" {
		return "failure"
	}
	return "success"
}

func reviewHistory(events []core.Event) []github.ReviewHistoryItem {
	var history []github.ReviewHistoryItem
	maxRound := -1
	roundResults := map[int]string{}
	for _, event := range events {
		if event.Kind == "review.round_completed" {
			var result struct {
				Round   int    `json:"review_round"`
				Verdict string `json:"verdict"`
			}
			if json.Unmarshal(event.Payload, &result) == nil {
				roundResults[result.Round] = result.Verdict
			}
			continue
		}
		if event.Kind != "review.completed" {
			continue
		}
		var item struct {
			WorkOrderID   string `json:"review_work_order_id"`
			Verdict       string `json:"verdict"`
			ReasonCode    string `json:"reason_code"`
			Summary       string `json:"summary"`
			Feedback      string `json:"feedback"`
			ReviewerModel string `json:"reviewer_model"`
			Round         int    `json:"review_round"`
			Seat          int    `json:"review_seat"`
		}
		if json.Unmarshal(event.Payload, &item) != nil || item.WorkOrderID == "" {
			continue
		}
		if item.Round > maxRound {
			maxRound = item.Round
		}
		history = append(history, github.ReviewHistoryItem{WorkOrderID: item.WorkOrderID, Round: item.Round, Seat: item.Seat,
			Verdict: item.Verdict, ReasonCode: item.ReasonCode, Summary: item.Summary,
			Feedback: item.Feedback, ReviewerModel: item.ReviewerModel})
	}
	for i := range history {
		history[i].ResolutionState = "accepted"
		if history[i].Verdict != "changes_requested" {
			continue
		}
		history[i].ResolutionState = "unresolved"
		if history[i].Round < maxRound || (history[i].Round == 0 && i < len(history)-1) {
			history[i].ResolutionState = "superseded"
			for round := history[i].Round + 1; round <= maxRound; round++ {
				if roundResults[round] == "approve" {
					history[i].ResolutionState = "resolved"
				}
			}
			if history[i].Round == 0 && history[len(history)-1].Verdict == "approve" {
				history[i].ResolutionState = "resolved"
			}
		}
	}
	return history
}

// updateGitHubLifecycle writes the issue publication row. A write that turns
// the row failed runs under the notification hook, since it can open
// forge_failure (component-operator-notifications invariant 13). The store
// appends github_issue.publication_failed with the row, and that committed
// event is the occurrence.
func (d *Dispatcher) updateGitHubLifecycle(ctx context.Context, lifecycle core.GitHubLifecycle) error {
	if lifecycle.State != core.GitHubPublicationFailed {
		return d.Store.UpdateGitHubLifecycle(ctx, lifecycle)
	}
	ctx, done := d.watchTasks(ctx, lifecycle.TaskID)
	err := d.Store.UpdateGitHubLifecycle(ctx, lifecycle)
	done(err)
	return err
}

// updateReviewPublication writes the review publication row, under the
// notification hook when the write turns it failed. The store appends
// review.publication_failed with the row, and that committed event is the
// occurrence.
func (d *Dispatcher) updateReviewPublication(ctx context.Context, publication core.ReviewPublication) error {
	if publication.State != core.ReviewPublicationFailed {
		return d.Store.UpdateReviewPublication(ctx, publication)
	}
	ctx, done := d.watchTasks(ctx, publication.TaskID)
	err := d.Store.UpdateReviewPublication(ctx, publication)
	done(err)
	return err
}
