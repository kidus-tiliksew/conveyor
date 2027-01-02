package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

func TestGitHubIssuePublicationFirstAttemptPersistsLifecycleWithoutRetryActivity(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := githubIssuePublicationFixture(t)
	worker.dispatcher.PublishIssue = func(publishCtx context.Context, publication githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		if !publication.AllowCreate {
			t.Fatal("first publication did not permit create")
		}
		if err := publication.BeforeCreate(publishCtx); err != nil {
			t.Fatal(err)
		}
		return githubtrigger.IssuePublicationResult{Number: 42, URL: "https://github.com/acme/app/issues/42"}, nil
	}

	if err := worker.Work(ctx, githubIssuePublicationJob(taskID, 1)); err != nil {
		t.Fatal(err)
	}
	lifecycle, ok, err := st.GetGitHubLifecycle(ctx, taskID)
	if err != nil || !ok {
		t.Fatalf("lifecycle ok=%t err=%v", ok, err)
	}
	if lifecycle.State != core.GitHubPublicationPublished || lifecycle.CreateState != core.GitHubCreateConfirmed || lifecycle.Attempts != 1 || lifecycle.CreateAttempts != 1 {
		t.Fatalf("lifecycle=%+v", lifecycle)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "github_issue.publication_retry"); countErr != nil || count != 0 {
		t.Fatalf("retry events=%d err=%v", count, countErr)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "github_issue.publication_published"); countErr != nil || count != 1 {
		t.Fatalf("published events=%d err=%v", count, countErr)
	}
	assertForgeWriteAuthor(t, st, ctx, taskID, "github_issue.publication_published", core.ForgeAuthorWorkspace)
}

func TestGitHubIssuePublicationRecoverableFailureEmitsRetryActivityWithError(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := githubIssuePublicationFixture(t)
	wantErr := errors.New("GitHub create acknowledgement was lost")
	worker.dispatcher.PublishIssue = func(publishCtx context.Context, publication githubtrigger.IssuePublication) (githubtrigger.IssuePublicationResult, error) {
		if err := publication.BeforeCreate(publishCtx); err != nil {
			t.Fatal(err)
		}
		return githubtrigger.IssuePublicationResult{}, &githubtrigger.Error{Category: githubtrigger.ForgeRequest, Err: wantErr}
	}

	if err := worker.Work(ctx, githubIssuePublicationJob(taskID, 1)); !errors.Is(err, wantErr) {
		t.Fatalf("publication error=%v", err)
	}
	lifecycle, ok, err := st.GetGitHubLifecycle(ctx, taskID)
	if err != nil || !ok {
		t.Fatalf("lifecycle ok=%t err=%v", ok, err)
	}
	if lifecycle.State != core.GitHubPublicationRetrying || lifecycle.CreateState != core.GitHubCreateReconciling || lifecycle.Attempts != 1 || lifecycle.CreateAttempts != 1 || lifecycle.ForgeErrorCategory != string(githubtrigger.ForgeRequest) || lifecycle.LastError != wantErr.Error() {
		t.Fatalf("lifecycle=%+v", lifecycle)
	}
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	retries := 0
	for _, event := range events {
		if event.Kind != "github_issue.publication_retry" {
			continue
		}
		retries++
		var payload core.GitHubLifecycle
		if err = json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ForgeErrorCategory != string(githubtrigger.ForgeRequest) || payload.LastError != wantErr.Error() {
			t.Fatalf("retry category=%q last_error=%q", payload.ForgeErrorCategory, payload.LastError)
		}
	}
	if retries != 1 {
		t.Fatalf("retry events=%d, want 1", retries)
	}
}

func githubIssuePublicationFixture(t *testing.T) (context.Context, store.Store, *githubIssuePublicationWorker, string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "github-publication-" + core.NewTaskID(), Workspace: "test", Repo: "app", Title: "Publish issue", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/app", SpecVersion: spec.Version}); err != nil {
		t.Fatal(err)
	}
	dispatcher := New(st, issuePublishingConfig(), nil)
	return ctx, st, &githubIssuePublicationWorker{dispatcher: dispatcher}, task.ID
}

func githubIssuePublicationJob(taskID string, attempt int) queue.Job {
	return testJob(queue.GitHubIssuePublicationArgs{WorkspaceID: "test", TaskID: taskID}, int64(attempt), attempt, 5)
}

func TestReviewPublicationRequiresAggregateCommentAndIgnoresEventTimestamp(t *testing.T) {
	t.Parallel()
	ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
	if err := st.AppendEvent(ctx, core.Event{
		TaskID: publication.TaskID, JobID: publication.JobID, Kind: "review.completed",
		At: publication.CreatedAt.Add(time.Second),
		Payload: core.JSONPayload(map[string]any{
			"review_work_order_id": publication.ReviewWorkOrderID,
			"verdict":              "approve",
			"reason_code":          "approved",
			"summary":              "All criteria pass.",
		}),
	}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	worker.dispatcher.PublishReview = func(_ context.Context, request githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
		calls++
		if request.ReviewWorkOrderID != publication.ReviewWorkOrderID || len(request.History) != 1 ||
			request.History[0].WorkOrderID != publication.ReviewWorkOrderID {
			t.Fatalf("publication request=%+v", request)
		}
		return githubtrigger.ReviewPublicationResult{CommentID: 51, ReviewedCommitSHA: "head-1"}, nil
	}

	if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if err != nil || stored.State != core.ReviewPublicationPublished || stored.CommentID != 51 || stored.ReviewedCommitSHA != "head-1" {
		t.Fatalf("stored publication=%+v err=%v", stored, err)
	}
	assertForgeWriteAuthor(t, st, ctx, publication.TaskID, "review.publication_published", core.ForgeAuthorWorkspace)
	if err = worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 2)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("published retry called GitHub %d times, want 1", calls)
	}
}

func assertForgeWriteAuthor(t *testing.T, st store.Store, ctx context.Context, taskID, kind string, want core.ForgeAuthorClass) {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != kind {
			continue
		}
		var payload struct {
			Class core.ForgeAuthorClass `json:"forge_author_class"`
		}
		if err := json.Unmarshal(events[i].Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Class != want {
			t.Fatalf("%s forge author class = %q, want %q", kind, payload.Class, want)
		}
		return
	}
	t.Fatalf("event %s not found", kind)
}

// The review comment links to the task page in Conveyor, and falls back to the
// task's issue only when the deployment has no usable public address.
func TestReviewPublicationLinksTheTaskPage(t *testing.T) {
	t.Parallel()
	ctx, _, worker, publication := reviewPublicationFixture(t, "approve")
	worker.dispatcher.PublicURL = "https://conveyor.example/"
	var got string
	worker.dispatcher.PublishReview = func(_ context.Context, request githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
		got = request.TaskLink
		return githubtrigger.ReviewPublicationResult{CommentID: 51, ReviewedCommitSHA: "head-1"}, nil
	}
	if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)); err != nil {
		t.Fatal(err)
	}
	if want := "https://conveyor.example/w/test/tasks/" + publication.TaskID; got != want {
		t.Fatalf("task link=%q, want %q", got, want)
	}

	issue := &core.GitHubLifecycle{IssueURL: "https://github.com/acme/app/issues/9"}
	for _, tc := range []struct {
		name, publicURL string
		task            core.Task
		want            string
	}{
		{"task page over the issue", "https://conveyor.example", core.Task{ID: "t-1", Workspace: "demo", Source: "github:acme/app#7", GitHub: issue}, "https://conveyor.example/w/demo/tasks/t-1"},
		{"published issue without an address", "", core.Task{ID: "t-1", Workspace: "demo", Source: "github:acme/app#7", GitHub: issue}, "https://github.com/acme/app/issues/9"},
		{"source address with an unusable address", "ftp://conveyor.example", core.Task{ID: "t-1", Workspace: "demo", Source: "https://github.com/acme/app/issues/7"}, "https://github.com/acme/app/issues/7"},
		{"source issue without an address", "", core.Task{ID: "t-1", Workspace: "demo", Source: "github:acme/app#7"}, "https://github.com/acme/app/issues/7"},
		{"nothing to link", "", core.Task{ID: "t-1", Workspace: "demo", Source: "mcp"}, ""},
	} {
		if link := reviewTaskLink(tc.publicURL, tc.task); link != tc.want {
			t.Errorf("%s: link=%q, want %q", tc.name, link, tc.want)
		}
	}
}

func TestReviewPublicationFailureKeepsInternalReviewAuthoritative(t *testing.T) {
	t.Parallel()
	ctx, st, worker, publication := reviewPublicationFixture(t, "approve")
	wantErr := errors.New("GitHub comment publication failed")
	worker.dispatcher.PublishReview = func(context.Context, githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
		return githubtrigger.ReviewPublicationResult{}, &githubtrigger.Error{Category: githubtrigger.ForgePermission, Err: wantErr}
	}
	if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)); !errors.Is(err, wantErr) {
		t.Fatalf("publication error=%v, want %v", err, wantErr)
	}
	stored, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if err != nil || stored.State != core.ReviewPublicationRetrying || stored.CommentID != 0 || stored.ForgeErrorCategory != string(githubtrigger.ForgePermission) || stored.LastError != wantErr.Error() {
		t.Fatalf("retrying publication=%+v err=%v", stored, err)
	}
	events, err := st.ListEvents(ctx, publication.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	var failurePayload core.ReviewPublication
	for _, event := range events {
		if event.Kind == "review.publication_retry" {
			if err = json.Unmarshal(event.Payload, &failurePayload); err != nil {
				t.Fatal(err)
			}
		}
	}
	if failurePayload.ForgeErrorCategory != string(githubtrigger.ForgePermission) || failurePayload.LastError != wantErr.Error() {
		t.Fatalf("review retry payload=%+v", failurePayload)
	}
	task, err := st.GetTask(ctx, publication.TaskID)
	if err != nil || task.State != core.TaskRunning || task.NextStage != core.StageReview {
		t.Fatalf("internal task changed after external failure: task=%+v err=%v", task, err)
	}

	worker.dispatcher.PublishReview = func(context.Context, githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
		return githubtrigger.ReviewPublicationResult{ReviewedCommitSHA: "head-1"}, nil
	}
	err = worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5))
	if err == nil || !strings.Contains(err.Error(), "required aggregate comment returned no comment ID") {
		t.Fatalf("missing-comment error=%v", err)
	}
	stored, getErr := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if getErr != nil || stored.State != core.ReviewPublicationFailed || stored.CommentID != 0 {
		t.Fatalf("failed publication=%+v err=%v", stored, getErr)
	}
}

func reviewPublicationFixture(t *testing.T, verdict string) (context.Context, store.Store, *reviewPublicationWorker, core.ReviewPublication) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	taskID := "review-publication-" + core.NewTaskID()
	task := core.Task{
		ID: taskID, Workspace: "test", Repo: "app", Branch: "conveyor/" + taskID,
		State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	jobID := taskID + "-review-1"
	if err := st.CreateJob(ctx, core.Job{ID: jobID, TaskID: taskID, Stage: core.StageReview, State: core.JobDone}); err != nil {
		t.Fatal(err)
	}
	publication := core.ReviewPublication{
		ReviewWorkOrderID: jobID, TaskID: taskID, JobID: jobID,
		Verdict: verdict, ReasonCode: "approved", Summary: "All criteria pass.",
	}
	if err := st.QueueReviewPublication(ctx, publication); err != nil {
		t.Fatal(err)
	}
	publication, err := st.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := New(st, &config.Config{
		Workspace: "test",
		Repos:     []config.Repo{{Name: "app", GitHub: "acme/app"}},
	}, nil)
	return ctx, st, &reviewPublicationWorker{dispatcher: dispatcher}, publication
}

func reviewPublicationJob(workOrderID string, attempt int) queue.Job {
	return testJob(queue.ReviewPublicationArgs{WorkspaceID: "test", ReviewWorkOrderID: workOrderID}, int64(attempt), attempt, 5)
}

func TestDispatchDuplicateWithActiveConflictFixIsAcknowledged(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, true)
	duplicate := store.ErrDispatchJobConflict

	if err := worker.handleFailure(ctx, dispatchTaskJob(taskID, 1, 5), duplicate); err != nil {
		t.Fatalf("duplicate recovery error = %v", err)
	}
	current, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskRunning || current.NextStage != core.StageImplement {
		t.Fatalf("task after idempotent recovery = %+v", current)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "dispatch.failed"); countErr != nil || count != 0 {
		t.Fatalf("dispatch.failed events = %d, err = %v", count, countErr)
	}
}

func TestDispatchGenuineFailureStillRequeues(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, false)
	wantErr := errors.New("database unavailable")

	if err := worker.handleFailure(ctx, dispatchTaskJob(taskID, 1, 5), wantErr); !errors.Is(err, wantErr) {
		t.Fatalf("failure error = %v, want %v", err, wantErr)
	}
	current, err := st.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskQueued || current.NextStage != core.StageImplement {
		t.Fatalf("task after genuine failure = %+v", current)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "dispatch.failed"); countErr != nil || count != 1 {
		t.Fatalf("dispatch.failed events = %d, err = %v", count, countErr)
	}
}

// The last attempt records its failure, returns the running task to the queue,
// and parks it, in that order (component-durable-queue rule 9).
func TestDispatchFinalRunningFailureParksWithFailFinal(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, false)
	wantErr := errors.New("database unavailable")
	job := dispatchTaskJob(taskID, queue.DispatchTaskMaxAttempts, queue.DispatchTaskMaxAttempts)
	job.ID = "job/dispatch_task:" + taskID + "@3"

	if err := worker.handleFailure(ctx, job, wantErr); !errors.Is(err, wantErr) {
		t.Fatalf("failure error = %v, want %v", err, wantErr)
	}
	requireFailFinal(t, st, ctx, taskID, job.ID, "database unavailable", true)
	recorded, found, err := st.GetDispatchFailure(ctx, taskID, job.ID)
	if want := (store.DispatchFailure{JobID: job.ID, Attempt: job.Attempt, MaxAttempts: job.MaxAttempts, Error: "database unavailable"}); err != nil || !found || recorded != want {
		t.Fatalf("recorded failure=%+v found=%t err=%v, want %+v", recorded, found, err, want)
	}
}

func TestDispatchRetryDelayTableMatchesSpec(t *testing.T) {
	t.Parallel()
	if queue.DispatchTaskRetryLimit != 5 || queue.DispatchTaskMaxAttempts != 6 {
		t.Fatalf("retry limit/max attempts = %d/%d, want 5/6", queue.DispatchTaskRetryLimit, queue.DispatchTaskMaxAttempts)
	}
	wants := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second}
	for attempt, want := range wants {
		attempt := attempt + 1
		if got := queue.DispatchTaskRetryDelay(attempt); got != want {
			t.Fatalf("attempt %d retry delay = %s, want %s", attempt, got, want)
		}
	}
	if got := queue.DispatchTaskRetryDelay(6); got != queue.DispatchRetryMaximumDelay {
		t.Fatalf("retry cap = %s, want %s", got, queue.DispatchRetryMaximumDelay)
	}
}

func TestShutdownCancellationSnoozesWithoutFailure(t *testing.T) {
	t.Parallel()
	ctx, st, worker, taskID := dispatchFailureFixture(t, false)
	marker := &ShutdownMarker{}
	marker.Mark()
	worker.shutdown = marker
	worker.dispatcher.Store = &cancelledDispatchStore{Store: st}

	err := worker.Work(ctx, dispatchTaskJob(taskID, 3, queue.DispatchTaskMaxAttempts))
	var snooze *queue.SnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != shutdownRetryDelay {
		t.Fatalf("shutdown result=%v, want %s snooze", err, shutdownRetryDelay)
	}
	if count, countErr := st.CountEvents(ctx, taskID, "dispatch.failed"); countErr != nil || count != 0 {
		t.Fatalf("dispatch.failed events=%d err=%v, want 0", count, countErr)
	}
	current, getErr := st.GetTask(ctx, taskID)
	if getErr != nil || current.State != core.TaskRunning {
		t.Fatalf("task=%+v err=%v, want unchanged running task", current, getErr)
	}
}

type cancelledDispatchStore struct{ store.Store }

func (s *cancelledDispatchStore) GetTask(context.Context, string) (core.Task, error) {
	return core.Task{}, context.Canceled
}

// TestDispatchJobCompletesWhileTaskWaitsForAClaim: a queued MCP-stage task
// gets its work order and then waits for a claimant. The job must complete
// there, not snooze: on the log a snooze is a claim and a snooze appended
// every second for as long as the task waits.
func TestDispatchJobCompletesWhileTaskWaitsForAClaim(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	cfg := &config.Config{
		Workspace: "test",
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
		Repos: []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}},
	}
	st := store.NewMemoryWithConfig(cfg)
	taskID := "dispatch-wait-" + core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskQueued, NextStage: core.StageSpec, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	worker := &dispatchTaskWorker{dispatcher: New(st, cfg, nil), shutdown: &ShutdownMarker{}}
	for round := 1; round <= 2; round++ {
		if err := worker.Work(ctx, dispatchTaskJob(taskID, round, queue.DispatchTaskMaxAttempts)); err != nil {
			t.Fatalf("round %d: %v, want the job to complete", round, err)
		}
	}
	orders, err := st.ListTaskWorkOrders(ctx, taskID)
	if err != nil || len(orders) != 1 || orders[0].Stage != core.StageSpec || orders[0].State != core.WorkOrderQueued {
		t.Fatalf("orders=%+v err=%v, want one queued spec order", orders, err)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskQueued || task.NextStage != core.StageSpec {
		t.Fatalf("task=%+v err=%v, want still queued at spec", task, err)
	}
}

// TestDispatchJobCompletesForHistoricalClaim: a claimed implement order may
// sit behind a later review order after a bounce. The historical claim still
// owns executor exclusivity, so queue dispatch completes rather than returning
// a one-second snooze for every redelivery (component-durable-queue; DEC-62).
func TestDispatchJobCompletesForHistoricalClaim(t *testing.T) {
	t.Parallel()
	runHistoricalClaimDispatch(t, false)
}

func TestDispatchJobCompletesForExpiredHistoricalClaim(t *testing.T) {
	t.Parallel()
	runHistoricalClaimDispatch(t, true)
}

func runHistoricalClaimDispatch(t *testing.T, expired bool) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	cfg := &config.Config{
		Workspace: "test",
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
		Repos: []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}},
	}
	st := store.NewMemoryWithConfig(cfg)
	taskID := "dispatch-historical-claim-" + core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	first := taskID + "-implement-1"
	if err := st.CreateJob(ctx, core.Job{ID: first, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: first, TaskID: taskID, JobID: first, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.ClaimWorkOrder(ctx, st, first, core.WorkOrderClaim{SessionID: "historical-claim-session", ClientToken: "historical-claim-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if expired {
		order, err := st.GetWorkOrder(ctx, first)
		if err != nil {
			t.Fatal(err)
		}
		order.LeaseExpiresAt = time.Now().UTC().Add(-time.Second)
		if err := storetest.For(st).UpdateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
	}
	later := taskID + "-review-1-seat-1"
	if err := st.CreateJob(ctx, core.Job{ID: later, TaskID: taskID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: later, TaskID: taskID, JobID: later, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	ops := taskops.New(st)
	if _, err := ops.Perform(ctx, taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Perform(ctx, taskID, taskops.Command{Kind: core.TaskDispatchStart}); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.Perform(ctx, taskID, taskops.Command{Kind: core.TaskStageBounce, NextStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	worker := &dispatchTaskWorker{dispatcher: New(st, cfg, nil), shutdown: &ShutdownMarker{}}
	for round := 1; round <= 3; round++ {
		if err := worker.Work(ctx, dispatchTaskJob(taskID, round, queue.DispatchTaskMaxAttempts)); err != nil {
			var snooze *queue.SnoozeError
			if errors.As(err, &snooze) {
				t.Fatalf("round %d returned snooze %s for historical claim", round, snooze.Duration)
			}
			t.Fatalf("round %d: %v", round, err)
		}
	}
	if got, err := st.CountEvents(ctx, taskID, "dispatch.reconciled"); err != nil || got != 0 {
		t.Fatalf("dispatch.reconciled=%d err=%v, want no queue churn", got, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, taskID)
	if err != nil || len(orders) != 2 {
		t.Fatalf("orders=%+v err=%v, want only historical and review orders", orders, err)
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskQueued || task.NextStage != core.StageImplement {
		t.Fatalf("task=%+v err=%v, want queued implement task", task, err)
	}
}

func TestQueueRescueThresholdUsesLargestRouteAndFallback(t *testing.T) {
	t.Parallel()
	configs := map[string]*config.Config{
		"a": {Routing: config.Routing{Triage: config.TriageRoute{Timeout: 20 * time.Minute}, Stages: map[string]config.StageRoute{
			"spec": {Timeout: 3 * time.Hour},
		}}},
		"b": {Routing: config.Routing{Triage: config.TriageRoute{Timeout: time.Hour}}},
	}
	got, err := QueueRescueThreshold(configs)
	if err != nil || got != 3*time.Hour+QueueRescueSafetyMargin {
		t.Fatalf("rescue threshold=%s err=%v", got, err)
	}
	short := map[string]*config.Config{"short": {Routing: config.Routing{Triage: config.TriageRoute{Timeout: 20 * time.Minute}, Stages: map[string]config.StageRoute{
		"spec": {Timeout: 30 * time.Minute},
	}}}}
	got, err = QueueRescueThreshold(short)
	if err != nil || got != 30*time.Minute+QueueRescueSafetyMargin {
		t.Fatalf("short-route rescue threshold=%s err=%v", got, err)
	}
	if err = ValidateQueueRescueThreshold("short", short["short"], 30*time.Minute); err == nil || !strings.Contains(err.Error(), "short/spec") {
		t.Fatalf("validation error=%v, want offending spec route", err)
	}
	got, err = QueueRescueThreshold(nil)
	if err != nil || got != config.DefaultStageTimeout+QueueRescueSafetyMargin {
		t.Fatalf("fallback rescue threshold=%s err=%v", got, err)
	}
}

func dispatchFailureFixture(t *testing.T, withConflictFix bool) (context.Context, store.Store, *dispatchTaskWorker, string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	taskID := "dispatch-failure-" + core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: "test", Repo: "app", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if withConflictFix {
		job := core.Job{ID: taskID + "-implement-1", TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: taskID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict"}); err != nil {
			t.Fatal(err)
		}
	}
	dispatcher := New(st, &config.Config{Workspace: "test"}, nil)
	return ctx, st, &dispatchTaskWorker{dispatcher: dispatcher}, taskID
}

func dispatchTaskJob(taskID string, attempt, maxAttempts int) queue.Job {
	return testJob(queue.DispatchTaskArgs{WorkspaceID: "test", TaskID: taskID}, int64(attempt), attempt, maxAttempts)
}

// TestBackgroundEventActorsAreExplicit drives the dispatcher, a dispatch job,
// and the order clock from contexts that carry no actor. Each records its
// events under the system actor it binds where the work starts, never under a
// silent default, including through a cancellation-independent context
// (component-persistence, Actor context).
func TestBackgroundEventActorsAreExplicit(t *testing.T) {
	setupCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	bare := store.WithWorkspace(t.Context(), "test")
	cfg := &config.Config{
		Workspace: "test",
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
		Repos: []config.Repo{{Name: "app", URL: "https://example.test/app.git", Base: "main"}},
	}
	st := store.NewMemoryWithConfig(cfg)
	createTask := func(id string) {
		t.Helper()
		if err := st.CreateTask(setupCtx, core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, NextStage: core.StageSpec, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	requireActor := func(taskID, kind, actorID string) {
		t.Helper()
		events, err := st.ListEvents(setupCtx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Kind == kind {
				if event.ActorID != actorID || event.ActorRole != core.ActorSystem {
					t.Fatalf("%s %s actor=%s/%s, want %s/system", taskID, kind, event.ActorID, event.ActorRole, actorID)
				}
				return
			}
		}
		t.Fatalf("%s has no %s event", taskID, kind)
	}
	dispatcher := New(st, cfg, nil)

	createTask("dispatch-now")
	cancelled, cancel := context.WithCancel(bare)
	cancel()
	if err := dispatcher.DispatchNow(context.WithoutCancel(cancelled), "dispatch-now"); err != nil {
		t.Fatal(err)
	}
	requireActor("dispatch-now", "work_order.created", "dispatcher")

	createTask("dispatch-job")
	job := dispatchTaskJob("dispatch-job", 1, queue.DispatchTaskMaxAttempts)
	worker := &dispatchTaskWorker{dispatcher: dispatcher, shutdown: &ShutdownMarker{}}
	if err := worker.Work(bare, job); err != nil {
		t.Fatal(err)
	}
	requireActor("dispatch-job", "work_order.created", "queue:"+job.ID)

	orders, err := st.ListTaskWorkOrders(setupCtx, "dispatch-job")
	if err != nil || len(orders) != 1 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(setupCtx, orders[0].ID, core.WorkOrderClaim{SessionID: "expiring", ClientToken: "expiring", ClaimantID: core.TaskRunClaimantID("usr-run"), OwnerUserID: "usr-run", Lease: time.Nanosecond, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	clock := &orderClockWorker{dispatcher: dispatcher}
	clockJob := testJob(queue.OrderClockArgs{WorkspaceID: "test"}, 7, 1, 1)
	if err := clock.Work(t.Context(), clockJob); err != nil {
		t.Fatal(err)
	}
	requireActor("dispatch-job", "work_order.expired", "queue:"+clockJob.ID)
	if actor := store.ActorFromContext(context.WithoutCancel(cancelled)); actor != (store.Actor{}) {
		t.Fatalf("bare context gained an actor: %+v", actor)
	}
}

// TestCompanionWebhookDeliveryRegistration proves the companion_webhook_delivery
// registration: bounded exponential retry between at most five attempts, no
// discard handler, and a handler that completes the job unsent when no
// deliverer is configured (component-companions, State and failure;
// req-companion-connections AC-4.2).
func TestCompanionWebhookDeliveryRegistration(t *testing.T) {
	d := New(store.NewMemory(), &config.Config{}, nil)
	var found *queue.Registration
	registrations := d.Registrations(&ShutdownMarker{})
	for i := range registrations {
		if registrations[i].Kind == (queue.CompanionWebhookDeliveryArgs{}).Kind() {
			found = &registrations[i]
		}
	}
	if found == nil || found.RetryDelay == nil || found.Discarded != nil || found.HideKeyInLogs {
		t.Fatalf("registration = %+v", found)
	}
	for attempt, want := range map[int]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 3: 40 * time.Second, 30: 5 * time.Minute} {
		if got := found.RetryDelay(attempt); got != want {
			t.Fatalf("retry delay after attempt %d = %s, want %s", attempt, got, want)
		}
	}
	args, err := json.Marshal(queue.CompanionWebhookDeliveryArgs{WorkspaceID: "test", CompanionID: "cmp_0123456789abcdef01234567", DeliveryID: "dlv_1", Body: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := found.Handle(t.Context(), queue.Job{WorkspaceID: "test", Kind: found.Kind, Attempt: 1, MaxAttempts: queue.CompanionWebhookMaxAttempts, Args: args}); err != nil {
		t.Fatalf("a job without a deliverer err=%v", err)
	}
}
