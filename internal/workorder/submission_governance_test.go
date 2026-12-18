package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type governanceSubmissionFixture struct {
	ctx     context.Context
	st      store.Store
	task    core.Task
	job     core.Job
	design  core.SystemDesign
	service *Service
	opened  int
}

func newGovernanceSubmission(t *testing.T) *governanceSubmissionFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "DESIGN-gov", Title: "Gov", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Gov\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "task-gov", Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/gov", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	f := &governanceSubmissionFixture{ctx: ctx, st: st, task: task, job: job, design: design}
	f.service = &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/change.go"}, nil
		},
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			f.opened++
			return nil
		},
	}
	prepareSubmissionTest(f.service)
	return f
}

func (f *governanceSubmissionFixture) events(t *testing.T) int {
	t.Helper()
	events, err := f.st.ListEvents(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

func TestPreviewSubmissionGovernanceWritesNothing(t *testing.T) {
	f := newGovernanceSubmission(t)
	before := f.events(t)
	result, err := f.service.PreviewSubmissionGovernance(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result["governance_candidates"])
	if !strings.Contains(string(raw), f.design.ID) {
		t.Fatalf("candidates=%s", raw)
	}
	order, err := f.st.GetWorkOrder(f.ctx, f.job.ID)
	if err != nil || order.State != core.WorkOrderClaimed || f.opened != 0 || f.events(t) != before {
		t.Fatalf("preview wrote state order=%+v opened=%d events %d→%d err=%v", order, f.opened, before, f.events(t), err)
	}
	context, err := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
	if err != nil || len(context.Designs) != 0 {
		t.Fatalf("preview attached=%+v err=%v", context, err)
	}
}

func TestSubmitForReviewDefaultAttachesGovernance(t *testing.T) {
	f := newGovernanceSubmission(t)
	result, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service))
	if err != nil {
		t.Fatal(err)
	}
	governance, _ := result["governance"].(core.SubmissionGovernanceResult)
	if len(governance.Attached) != 1 || governance.Attached[0].ID != f.design.ID || len(governance.Skipped) != 0 {
		t.Fatalf("governance=%+v", result["governance"])
	}
	context, err := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
	if err != nil || len(context.Designs) != 1 || context.Designs[0].ID != f.design.ID {
		t.Fatalf("context=%+v err=%v", context, err)
	}
}

func TestSubmitForReviewSkipWithReason(t *testing.T) {
	f := newGovernanceSubmission(t)
	result, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service), nil, []core.SubmissionGovernanceDisposition{{
		DesignID: f.design.ID, Disposition: core.SubmissionGovernanceSkip, Reason: "invariants do not apply to internal/change.go",
	}})
	if err != nil {
		t.Fatal(err)
	}
	governance, _ := result["governance"].(core.SubmissionGovernanceResult)
	if len(governance.Attached) != 0 || len(governance.Skipped) != 1 || governance.Skipped[0].ID != f.design.ID {
		t.Fatalf("governance=%+v", result["governance"])
	}
	context, err := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
	if err != nil || len(context.Designs) != 0 {
		t.Fatalf("skip attached=%+v err=%v", context, err)
	}
}

func TestSubmitForReviewGovernanceDispositionsRefusedBeforeSideEffects(t *testing.T) {
	for _, test := range []struct {
		name         string
		dispositions []core.SubmissionGovernanceDisposition
		want         string
	}{
		{name: "empty reason", dispositions: []core.SubmissionGovernanceDisposition{{DesignID: "DESIGN-gov", Disposition: core.SubmissionGovernanceSkip, Reason: "  "}}, want: "reason"},
		{name: "unknown disposition", dispositions: []core.SubmissionGovernanceDisposition{{DesignID: "DESIGN-gov", Disposition: "hold"}}, want: "disposition"},
		{name: "repeated id", dispositions: []core.SubmissionGovernanceDisposition{
			{DesignID: "DESIGN-gov", Disposition: core.SubmissionGovernanceAttach},
			{DesignID: "DESIGN-gov", Disposition: core.SubmissionGovernanceSkip, Reason: "no"},
		}, want: "repeated"},
		{name: "non-candidate", dispositions: []core.SubmissionGovernanceDisposition{{DesignID: "DESIGN-missing", Disposition: core.SubmissionGovernanceAttach}}, want: "not a current candidate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newGovernanceSubmission(t)
			before := f.events(t)
			_, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service), nil, test.dispositions)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err=%v want %q", err, test.want)
			}
			order, orderErr := f.st.GetWorkOrder(f.ctx, f.job.ID)
			context, contextErr := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
			if orderErr != nil || contextErr != nil || order.State != core.WorkOrderClaimed || f.opened != 0 || f.events(t) != before || len(context.Designs) != 0 {
				t.Fatalf("side effects order=%+v context=%+v opened=%d events %d→%d", order, context, f.opened, before, f.events(t))
			}
		})
	}
}

func TestSubmitForReviewGovernanceReplayMatchesFirst(t *testing.T) {
	f := newGovernanceSubmission(t)
	first, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service), nil, []core.SubmissionGovernanceDisposition{{
		DesignID: f.design.ID, Disposition: core.SubmissionGovernanceSkip, Reason: "invariants do not apply",
	}})
	if err != nil {
		t.Fatal(err)
	}
	events := f.events(t)
	replay, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service))
	if err != nil || replay["replayed"] != true || f.events(t) != events {
		t.Fatalf("replay=%+v err=%v events %d→%d", replay, err, events, f.events(t))
	}
	firstGov, _ := json.Marshal(first["governance"])
	replayGov, _ := json.Marshal(replay["governance"])
	if string(firstGov) != string(replayGov) {
		t.Fatalf("replay governance %s != first %s", replayGov, firstGov)
	}
}

func TestSubmitForReviewReplayKeepsSuccessfulReceiptAfterFailedReconcile(t *testing.T) {
	f := newGovernanceSubmission(t)
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
	f.service.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	f.service.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
		pr := githubtrigger.SubmissionPullRequest{Number: 1, URL: "https://github.com/acme/app/pull/1"}
		pr.Head.SHA, pr.Head.Ref = submissionTestHead(f.service), f.task.Branch
		pr.Base.SHA, pr.Base.Ref = "base-sha", "main"
		return pr, nil
	}
	reconcileCalls := 0
	f.service.ReconcileSubmissionPR = func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
		reconcileCalls++
		if reconcileCalls == 1 {
			return errors.New("reconcile failed")
		}
		return nil
	}
	head := submissionTestHead(f.service)
	if _, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head); err == nil || !strings.Contains(refusalCauseText(err), "reconcile failed") {
		t.Fatalf("first submit err=%v", err)
	}
	order, err := f.st.GetWorkOrder(f.ctx, f.job.ID)
	context, contextErr := store.TaskContextForTask(f.ctx, f.st, f.task.ID)
	if err != nil || contextErr != nil || order.State != core.WorkOrderClaimed || len(context.Designs) != 1 {
		t.Fatalf("failed attempt order=%+v context=%+v err=%v", order, context, err)
	}
	success, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil {
		t.Fatal(err)
	}
	successGov, _ := success["governance"].(core.SubmissionGovernanceResult)
	if len(successGov.Attached) != 0 || len(successGov.Skipped) != 0 {
		t.Fatalf("retry receipt=%+v", successGov)
	}
	replay, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil || replay["replayed"] != true {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	replayGov, _ := replay["governance"].(core.SubmissionGovernanceResult)
	if len(replayGov.Attached) != 0 || len(replayGov.Skipped) != 0 || replayGov.Attached == nil || replayGov.Skipped == nil {
		t.Fatalf("replay receipt=%+v", replay["governance"])
	}
}

func TestSubmitForReviewReplayDoesNotDuplicateSkippedAttempts(t *testing.T) {
	f := newGovernanceSubmission(t)
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
	f.service.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	f.service.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
		pr := githubtrigger.SubmissionPullRequest{Number: 1, URL: "https://github.com/acme/app/pull/1"}
		pr.Head.SHA, pr.Head.Ref = submissionTestHead(f.service), f.task.Branch
		pr.Base.SHA, pr.Base.Ref = "base-sha", "main"
		return pr, nil
	}
	reconcileCalls := 0
	f.service.ReconcileSubmissionPR = func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
		reconcileCalls++
		if reconcileCalls == 1 {
			return errors.New("reconcile failed")
		}
		return nil
	}
	skip := []core.SubmissionGovernanceDisposition{{DesignID: f.design.ID, Disposition: core.SubmissionGovernanceSkip, Reason: "invariants do not apply"}}
	head := submissionTestHead(f.service)
	if _, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.job.ID, "implementer", head, nil, skip); err == nil {
		t.Fatal("expected reconcile failure")
	}
	success, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.job.ID, "implementer", head, nil, skip)
	if err != nil {
		t.Fatal(err)
	}
	successGov, _ := success["governance"].(core.SubmissionGovernanceResult)
	if len(successGov.Skipped) != 1 || successGov.Skipped[0].Title != "Gov" {
		t.Fatalf("success=%+v", successGov)
	}
	replay, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil {
		t.Fatal(err)
	}
	replayGov, _ := replay["governance"].(core.SubmissionGovernanceResult)
	if len(replayGov.Skipped) != 1 || replayGov.Skipped[0].Title != "Gov" || replayGov.Skipped[0].Reason != "invariants do not apply" {
		t.Fatalf("replay=%+v", replayGov)
	}
}

func TestReplaySubmissionGovernancePropagatesEventReadFailure(t *testing.T) {
	f := newGovernanceSubmission(t)
	f.service.Store = compactEventErrorStore{Store: f.st, err: errors.New("event read failed")}
	order, err := f.st.GetWorkOrder(f.ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = f.service.replaySubmissionGovernance(f.ctx, order)
	if err == nil || !strings.Contains(err.Error(), "event read failed") {
		t.Fatalf("err=%v", err)
	}
}

func TestSubmitForReviewReplayOmitsGovernanceOnBaselinePayload(t *testing.T) {
	f := newGovernanceSubmission(t)
	head := submissionTestHead(f.service)
	first, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first["governance"]; !ok {
		t.Fatal("new submission omitted governance")
	}
	f.service.Store = baselineSubmissionEventStore{Store: f.st}
	replay, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", head)
	if err != nil || replay["replayed"] != true {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	if _, ok := replay["governance"]; ok {
		t.Fatalf("baseline replay included governance=%#v", replay["governance"])
	}
}

// baselineSubmissionEventStore serves the submitted work_order.updated event
// as the pre-upgrade payload, which has no governance field.
type baselineSubmissionEventStore struct {
	store.Store
}

func (s baselineSubmissionEventStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := s.Store.ListCompactEvents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	for i, event := range events {
		if event.Kind != "work_order.updated" {
			continue
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(event.Payload, &payload) != nil {
			continue
		}
		if _, ok := payload["governance"]; !ok {
			continue
		}
		delete(payload, "governance")
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		events[i].Payload = encoded
	}
	return events, nil
}

type compactEventErrorStore struct {
	store.Store
	err error
}

func (s compactEventErrorStore) ListCompactEvents(context.Context, string) ([]core.Event, error) {
	return nil, s.err
}
