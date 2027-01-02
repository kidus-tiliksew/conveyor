package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// A review route that still says in_process no longer runs a model at
// submission: the submission records its context freshness, waits for the
// MCP review round, and no model is called (DEC-132(2)).
func TestSubmitForReviewWithStaleInProcessRouteAwaitsMCPReview(t *testing.T) {
	t.Parallel()
	for _, recording := range []bool{true, false} {
		t.Run(fmt.Sprint(recording), func(t *testing.T) {
			ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
			st := store.NewMemory()
			task := core.Task{ID: "task-sync", Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/task-sync", BaseBranch: "main", Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": "base123", "head_sha": "abc123"})}); err != nil {
				t.Fatal(err)
			}
			job := core.Job{ID: "implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
			if err := st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
				t.Fatal(err)
			}
			claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "implement-session", ClientToken: "implement-token", Agent: "codex", Model: "implementer", Lease: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			bundle, err := pack.Load("../../pack")
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "test", MaxBounces: 2, Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{
				"review": {Execution: config.ExecutionInProcess, Timeout: time.Minute},
			}}}
			agent := &staticAgent{output: "```conveyor:review\n{\"verdict\":\"approve\",\"reason_code\":\"approved\",\"summary\":\"all criteria pass\",\"feedback\":\"\"}\n```"}
			dispatcher := dispatch.New(st, cfg, agent)
			dispatcher.Pack = bundle
			dispatcher.ReviewDiff = func(context.Context, *config.Config, core.Task) (string, error) {
				return "diff --git a/app.txt b/app.txt\n-v1\n+v2\n", nil
			}
			service := &Service{Store: st, Dispatcher: dispatcher, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}

			if _, err = service.Usage(ctx, claimed.ID, "implement-session", 100_000_000, 25_000_000); err != nil {
				t.Fatalf("high usage report failed: %v", err)
			}
			baseline, getErr := service.RefreshContext(ctx, claimed.ID, "implement-session", "")
			if getErr != nil {
				t.Fatal(getErr)
			}
			if !baseline.ObservationRecorded {
				t.Fatal(baseline)
			}
			correction, attachErr := st.CreateArtifact(ctx, core.Artifact{Name: "late-correction.md", ContentType: "text/markdown", TaskID: task.ID}, []byte("late correction"))
			if attachErr != nil {
				t.Fatal(attachErr)
			}
			if !recording {
				service.Store = &freshnessFixtureStore{Store: st, failObservation: true}
			}
			prepareSubmissionTest(service)
			result, err := service.SubmitForReview(ctx, claimed.ID, "implement-session", submissionTestHead(service))
			if err != nil {
				t.Fatal(err)
			}
			freshness, ok := result["context_freshness"].(core.ContextFreshness)
			if !ok || freshness.UnfetchedAdditions != 1 || freshness.ObservationRecorded != recording || freshness.Additions.Items[0].ArtifactID != correction.ID {
				t.Fatalf("submission freshness=%+v", result["context_freshness"])
			}
			if result["await_review"] != true || result["verdict"] != nil {
				t.Fatalf("result = %+v", result)
			}
			if agent.input.Prompt != "" {
				t.Fatalf("submission ran a review model: %s", agent.input.Prompt)
			}
			updated, err := st.GetTask(ctx, task.ID)
			if err != nil || updated.State == core.TaskApproved || updated.NextStage != core.StageReview {
				t.Fatalf("task = %+v err=%v", updated, err)
			}
		})
	}
}

type failingSubmissionGovernanceStore struct {
	store.Store
	err error
}

func (s failingSubmissionGovernanceStore) AttachSubmissionGovernance(context.Context, string, string, []string, store.SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error) {
	return core.SubmissionGovernanceResult{}, s.err
}

func TestSubmitForReviewGovernanceFailuresPrecedeReviewSideEffects(t *testing.T) {
	for _, test := range []struct {
		name       string
		pathErr    error
		attachErr  error
		wantDetail string
	}{
		{name: "diff resolution", pathErr: errors.New("diff unavailable"), wantDetail: "resolve submission diff changed paths"},
		{name: "atomic attachment", attachErr: errors.New("transaction rolled back"), wantDetail: "attach submission governance"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
			base := store.NewMemory()
			design, version, err := base.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-submit-failure", Title: "Submit failure", Category: "Architecture"}, core.SystemDesignVersion{
				Content: "# Submit\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = base.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
				t.Fatal(err)
			}
			task := core.Task{ID: "submission-failure-" + strings.ReplaceAll(test.name, " ", "-"), Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/failure", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
			if err = base.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			job := core.Job{ID: task.ID + "-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
			if err = base.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			if err = storetest.For(base).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
				t.Fatal(err)
			}
			if _, err = storetest.For(base).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
			dispatcher := dispatch.New(base, cfg, nil)
			dispatcher.DisableMemoryQueueForTest()
			var serviceStore store.Store = base
			if test.attachErr != nil {
				serviceStore = failingSubmissionGovernanceStore{Store: base, err: test.attachErr}
			}
			opened := 0
			service := &Service{Store: serviceStore, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
				SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
					return []string{"internal/change.go"}, test.pathErr
				},
				ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
					opened++
					return errors.New("unexpected reconciliation")
				},
			}
			prepareSubmissionTest(service)
			if _, err = service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service)); err == nil || !strings.Contains(refusalCauseText(err), test.wantDetail) {
				t.Fatalf("submit error=%v", err)
			}
			order, orderErr := base.GetWorkOrder(ctx, job.ID)
			current, taskErr := base.GetTask(ctx, task.ID)
			context, contextErr := store.TaskContextForTask(ctx, base, task.ID)
			if orderErr != nil || taskErr != nil || contextErr != nil || order.State != core.WorkOrderClaimed || current.NextStage != core.StageImplement || opened != 0 || len(context.Designs) != 0 {
				t.Fatalf("order=%+v task=%+v context=%+v opened=%d errs=%v/%v/%v", order, current, context, opened, orderErr, taskErr, contextErr)
			}
		})
	}
}

func TestSubmissionDerivedGovernanceAttachesWithoutAProposalWait(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	design, confirmed, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-derived-gate", Title: "Derived gate", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Gate\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/workorder/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, confirmed.Version); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: "submission-derived-gate", Workspace: "test", Repo: "app", Title: "Gate change", Branch: "conveyor/derived-gate", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err = st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Proposed\n\n```conveyor:governs\n- repo: app\n  paths:\n    - internal/workorder/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: task.ID}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
	}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/workorder/service.go"}, nil
	}}
	prepareSubmissionTest(service)
	if _, err = service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service)); err != nil {
		t.Fatal(err)
	}
	context, err := store.TaskContextForTask(ctx, st, task.ID)
	if err != nil || len(context.Designs) != 1 || context.Designs[0].ID != design.ID {
		t.Fatalf("derived context=%+v err=%v", context, err)
	}
	if err = dispatcher.DispatchNow(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var review core.WorkOrder
	for _, order := range orders {
		if order.Stage == core.StageReview {
			review = order
		}
	}
	if review.ID == "" {
		t.Fatalf("review order missing: %+v", orders)
	}
	// Diff-derived attachment stays and only the proposal wait goes
	// (req-task-centric-delivery AC-6.1, AC-6.2; req-260810-23b69f REQ-3).
	claimed, err := service.Claim(ctx, review.ID, core.WorkOrderClaim{SessionID: "reviewer", ClientToken: "review-secret", ClaimantID: "reviewer", Lease: time.Minute})
	if err != nil {
		t.Fatalf("pending proposal withheld the derived review claim: %v", err)
	}
	pinned := false
	for _, pin := range claimed.GovernanceSnapshot.Designs {
		pinned = pinned || (pin.ID == design.ID && pin.Version == confirmed.Version)
	}
	if !pinned {
		t.Fatalf("diff-derived design was not pinned at its confirmed version: %+v", claimed.GovernanceSnapshot.Designs)
	}
}

// evidenceSubmissionFixture is one valid claimed implementation submission
// with a two-seat review panel and recorded PR body.
type evidenceSubmissionFixture struct {
	ctx       context.Context
	st        store.Store
	task      core.Task
	otherTask core.Task
	job       core.Job
	service   *Service
	openCalls *int
	prBody    *string
}

func newEvidenceSubmissionFixture(t *testing.T, wrap ...func(store.Store) store.Store) evidenceSubmissionFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	var st store.Store = store.NewMemory()
	for _, apply := range wrap {
		st = apply(st)
	}
	task := core.Task{
		ID: "evidence-task", Workspace: "demo", Repo: "app", Source: "roadmap:phase-5.4",
		Title: "Evidence change", Branch: "conveyor/evidence-task", BaseBranch: "main",
		State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
	}
	otherTask := core.Task{ID: "other-task", Workspace: "demo", Repo: "app", State: core.TaskRunning, CreatedAt: time.Now()}
	for _, candidate := range []core.Task{task, otherTask} {
		if err := st.CreateTask(ctx, candidate); err != nil {
			t.Fatal(err)
		}
	}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-evidence"), OwnerUserID: "usr-evidence", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace: "demo", MaxBounces: 2,
		Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}},
		Review: config.ReviewPanel{Seats: []config.ReviewSeat{
			{}, {},
		}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},
	}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	openCalls := 0
	prBody := ""
	service := &Service{
		Store: st, Dispatcher: dispatcher, Pack: bundle,
		ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReconcileSubmissionPR: func(_ context.Context, _ string, _ githubtrigger.SubmissionPullRequest, body string) error {
			openCalls++
			prBody = body
			return nil
		},
		ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
			return githubtrigger.ReviewTarget{Number: 54, BaseSHA: "base123", HeadSHA: "abc123"}, nil
		},
	}
	return evidenceSubmissionFixture{ctx: ctx, st: st, task: task, otherTask: otherTask, job: job, service: service, openCalls: &openCalls, prBody: &prBody}
}

// submitAndClaimSeats submits the implementation, dispatches the review panel,
// and returns each seat's served verification-evidence references.
func (f evidenceSubmissionFixture) submitAndClaimSeats(t *testing.T) [][]ArtifactReference {
	t.Helper()
	prepareSubmissionTest(f.service)
	result, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", submissionTestHead(f.service))
	if err != nil || result["await_review"] != true || *f.openCalls != 1 {
		t.Fatalf("submit=%+v open_calls=%d err=%v", result, *f.openCalls, err)
	}
	order, err := f.st.GetWorkOrder(f.ctx, f.job.ID)
	if err != nil || order.State != core.WorkOrderSubmitted {
		t.Fatalf("implementation order=%+v err=%v", order, err)
	}
	links, err := f.st.ListLineageLinks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantRange := core.CommitRangeLineageID("acme/app", "base123", "abc123")
	foundPR, foundRange := false, false
	for _, link := range links {
		foundPR = foundPR || (link.Kind == "submitted_as" && link.DstID == core.PullRequestLineageID("acme/app", 54))
		foundRange = foundRange || (link.Kind == "submitted_range" && link.DstID == wantRange)
	}
	if !foundPR || !foundRange {
		t.Fatalf("submission lineage=%+v", links)
	}
	if err = f.service.Dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var seats [][]ArtifactReference
	for _, order := range orders {
		if order.Stage != core.StageReview {
			continue
		}
		session := "review-session-" + order.ID
		claimed, claimErr := f.service.Claim(f.ctx, order.ID, core.WorkOrderClaim{SessionID: session, ClientToken: "review-secret-" + order.ID, ClaimantID: "reviewer", OwnerUserID: "usr-reviewer", Lease: time.Minute})
		if claimErr != nil {
			t.Fatal(claimErr)
		}
		if claimed.ServedRequirementSnapshot == nil {
			t.Fatalf("seat %s did not pin an empty served-requirement snapshot", order.ID)
		}
		if len(claimed.ServedRequirementSnapshot) != 0 {
			t.Fatalf("seat %s snapshot=%+v, want empty", order.ID, claimed.ServedRequirementSnapshot)
		}
		reloaded, reloadErr := f.st.GetWorkOrder(f.ctx, order.ID)
		if reloadErr != nil {
			t.Fatal(reloadErr)
		}
		if reloaded.ServedRequirementSnapshot == nil || len(reloaded.ServedRequirementSnapshot) != 0 {
			t.Fatalf("seat %s reloaded snapshot=%+v, want non-nil empty", order.ID, reloaded.ServedRequirementSnapshot)
		}
		served, getErr := f.service.Get(f.ctx, order.ID, session)
		if getErr != nil {
			t.Fatal(getErr)
		}
		for _, reference := range served.VerificationEvidence {
			if reference.WorkOrderID != order.ID || reference.ReadTool != "read_artifact" || reference.DownloadURL != "" {
				t.Fatalf("seat %s reference=%+v", order.ID, reference)
			}
		}
		seats = append(seats, served.VerificationEvidence)
	}
	if len(seats) != 2 {
		t.Fatalf("review seats=%d orders=%+v", len(seats), orders)
	}
	return seats
}

// No workspace setting refuses a submission for missing verification
// evidence, and only eligible task-owned evidence reaches every review seat
// and the pull request (req-review-gates-evidence AC-8.1, AC-8.2, AC-8.3;
// DEC-53).
func TestSubmitForReviewAdmitsWithoutEvidenceAndPropagatesOnlyEligibleEvidence(t *testing.T) {
	addIneligible := func(t *testing.T, f evidenceSubmissionFixture) {
		t.Helper()
		if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{
			Name: "wrong-role.png", ContentType: "image/png", Role: core.ArtifactRoleTaskContext, TaskID: f.task.ID,
		}, testimage.PNG("wrong role")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CreateArtifact(f.ctx, core.Artifact{
			Name: "other.png", ContentType: "image/png", Role: core.ArtifactRoleVerificationEvidence, TaskID: f.otherTask.ID,
		}, testimage.PNG("cross task")); err != nil {
			t.Fatal(err)
		}
	}
	assertNoEvidenceServed := func(t *testing.T, f evidenceSubmissionFixture, seats [][]ArtifactReference) {
		t.Helper()
		if strings.Contains(*f.prBody, "<!-- conveyor:verification-evidence -->") {
			t.Fatalf("PR body lists evidence the task does not own: %s", *f.prBody)
		}
		for i, seat := range seats {
			if len(seat) != 0 {
				t.Fatalf("seat %d evidence=%+v, want none", i+1, seat)
			}
		}
	}

	t.Run("no evidence", func(t *testing.T) {
		f := newEvidenceSubmissionFixture(t)
		assertNoEvidenceServed(t, f, f.submitAndClaimSeats(t))
	})

	t.Run("only ineligible evidence", func(t *testing.T) {
		f := newEvidenceSubmissionFixture(t)
		addIneligible(t, f)
		assertNoEvidenceServed(t, f, f.submitAndClaimSeats(t))
	})

	t.Run("eligible owned evidence", func(t *testing.T) {
		f := newEvidenceSubmissionFixture(t)
		addIneligible(t, f)
		evidence, err := f.st.CreateArtifact(f.ctx, core.Artifact{
			Name: "exercised UI `proof`.png", ContentType: "image/png; charset=binary",
			Role: core.ArtifactRoleVerificationEvidence, TaskID: f.task.ID,
			DownloadURL: "https://control-plane.invalid/private?token=secret",
		}, testimage.PNG("valid evidence"))
		if err != nil {
			t.Fatal(err)
		}
		seats := f.submitAndClaimSeats(t)
		prBody := *f.prBody
		if strings.Count(prBody, "<!-- conveyor:verification-evidence -->") != 1 ||
			!strings.Contains(prBody, "**Evidence attached in Conveyor:** `exercised UI 'proof'.png` (PNG)\n") ||
			strings.Contains(prBody, evidence.ID) || strings.Contains(prBody, "bytes") ||
			strings.Contains(prBody, "control-plane.invalid") || strings.Contains(prBody, "token=secret") {
			t.Fatalf("unsafe or incomplete PR evidence body: %s", prBody)
		}
		for i, seat := range seats {
			if len(seat) != 1 || seat[0].ID != evidence.ID {
				t.Fatalf("seat %d evidence=%+v, want only %s", i+1, seat, evidence.ID)
			}
		}
	})
}

func TestSubmitForReviewWaitsForIssueAndPassesClosingReference(t *testing.T) {
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "issue-linked", Workspace: "test", Repo: "app", Title: "Linked change", Branch: "conveyor/issue-linked", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now()}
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
	lifecycle := core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/app", SpecVersion: spec.Version}
	if err = st.QueueGitHubLifecycle(ctx, lifecycle); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "issue-linked-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err = storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-executor"), OwnerUserID: "usr-executor", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}},
		IssuePublication: config.IssuePublication{Enabled: true, EnabledAt: time.Now().UTC().Add(-time.Hour)}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	opened := 0
	var body string
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, ReconcileSubmissionPR: func(_ context.Context, _ string, _ githubtrigger.SubmissionPullRequest, value string) error {
		opened++
		body = value
		return nil
	}, ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
		return githubtrigger.ReviewTarget{Number: 9, HeadSHA: "abc"}, nil
	}}
	prepareSubmissionTest(service)
	if _, err = service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service)); err == nil || !strings.Contains(err.Error(), "retry after publication") || opened != 0 {
		t.Fatalf("pending issue submit err=%v opened=%d", err, opened)
	}
	lifecycle, _, _ = st.GetGitHubLifecycle(ctx, task.ID)
	lifecycle.State = core.GitHubPublicationPublished
	lifecycle.IssueNumber = 42
	lifecycle.IssueURL = "https://github.com/acme/app/issues/42"
	if err = st.UpdateGitHubLifecycle(ctx, lifecycle); err != nil {
		t.Fatal(err)
	}
	prepareSubmissionTest(service)
	if _, err = service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service)); err != nil {
		t.Fatal(err)
	}
	if opened != 1 || !strings.Contains(body, "Closes #42") {
		t.Fatalf("reconciled=%d body=%q", opened, body)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundAttribution := false
	for _, event := range events {
		foundAttribution = foundAttribution || (event.Kind == "pull_request.opened" && strings.Contains(string(event.Payload), `"forge_author_class":"executing_user"`) && strings.Contains(string(event.Payload), `"forge_author_user_id":"usr-executor"`) && !strings.Contains(string(event.Payload), "executor-forge-token"))
	}
	if !foundAttribution {
		t.Fatalf("pull request attribution missing or unsafe: %+v", events)
	}
}

// The issue association is awaited only while issue publication is on and
// the task has an open or published lifecycle row (req-delivery-and-forge
// AC-8.2, AC-8.4; component-submission-merge).
func TestSubmitForReviewIssueAssociationFollowsPublicationSetting(t *testing.T) {
	on := config.IssuePublication{Enabled: true, EnabledAt: time.Now().UTC().Add(-time.Hour)}
	off := config.IssuePublication{EnabledAt: on.EnabledAt}
	for _, tc := range []struct {
		name        string
		publication config.IssuePublication
		lifecycle   core.GitHubPublicationState
		admitted    bool
	}{
		{name: "setting off with a queued lifecycle", publication: off, lifecycle: core.GitHubPublicationQueued, admitted: true},
		{name: "setting never set and no lifecycle", admitted: true},
		{name: "setting on and no lifecycle", publication: on, admitted: true},
		{name: "setting on and a skipped lifecycle", publication: on, lifecycle: core.GitHubPublicationSkipped, admitted: true},
		{name: "setting on and a queued lifecycle", publication: on, lifecycle: core.GitHubPublicationQueued},
		{name: "setting on and a failed lifecycle", publication: on, lifecycle: core.GitHubPublicationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithActor(context.Background(), store.SystemActor())
			st := store.NewMemory()
			task := core.Task{ID: "issue-setting", Workspace: "test", Repo: "app", Title: "Setting change", Branch: "conveyor/issue-setting", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now()}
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
			if tc.lifecycle != "" {
				if err = st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/app", SpecVersion: spec.Version}); err != nil {
					t.Fatal(err)
				}
				if tc.lifecycle != core.GitHubPublicationQueued {
					lifecycle, _, _ := st.GetGitHubLifecycle(ctx, task.ID)
					lifecycle.State = tc.lifecycle
					if tc.lifecycle == core.GitHubPublicationSkipped {
						lifecycle.Outcome = "skipped"
					}
					if err = st.UpdateGitHubLifecycle(ctx, lifecycle); err != nil {
						t.Fatal(err)
					}
				}
			}
			job := core.Job{ID: "issue-setting-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
			if err = st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			if err = storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
				t.Fatal(err)
			}
			if _, err = storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-executor"), OwnerUserID: "usr-executor", Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}, IssuePublication: tc.publication}
			dispatcher := dispatch.New(st, cfg, nil)
			dispatcher.DisableMemoryQueueForTest()
			opened := 0
			var body string
			service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, ReconcileSubmissionPR: func(_ context.Context, _ string, _ githubtrigger.SubmissionPullRequest, value string) error {
				opened++
				body = value
				return nil
			}, ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
				return githubtrigger.ReviewTarget{Number: 9, HeadSHA: "abc"}, nil
			}}
			prepareSubmissionTest(service)
			_, err = service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service))
			if !tc.admitted {
				if err == nil || !strings.Contains(err.Error(), "retry after publication") || opened != 0 {
					t.Fatalf("pending publication submit err=%v opened=%d", err, opened)
				}
				return
			}
			if err != nil {
				t.Fatalf("submission refused: %v", err)
			}
			if opened != 1 || strings.Contains(body, "Closes #") {
				t.Fatalf("reconciled=%d body=%q", opened, body)
			}
		})
	}
}

// newSourceLinkedSubmission is a claimed submission of a task that was filed
// from an issue in its own repository. Its service has no public address.
func newSourceLinkedSubmission(t *testing.T) (context.Context, *Service, string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	st := store.NewMemory()
	task := core.Task{ID: "source-linked", Workspace: "test", Repo: "app", Title: "Source change", Source: "github:acme/app#7", Branch: "conveyor/source-linked", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "source-linked-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-executor"), OwnerUserID: "usr-executor", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }, ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
		return githubtrigger.ReviewTarget{Number: 9, HeadSHA: "abc"}, nil
	}}
	return ctx, service, job.ID
}

// Both the body the executing machine opens the pull request with and the
// body reconciled at submission link the workspace task page under the
// injected public URL and close the same-repository source issue while issue
// publication is off.
func TestSubmissionBodiesLinkTaskPageAndCloseSourceIssue(t *testing.T) {
	var reconciled string
	ctx, service, order := newSourceLinkedSubmission(t)
	service.PublicURL = "https://conveyor.example/"
	service.ReconcileSubmissionPR = func(_ context.Context, _ string, _ githubtrigger.SubmissionPullRequest, value string) error {
		reconciled = value
		return nil
	}
	link := "Conveyor task [`source-linked`](https://conveyor.example/w/test/tasks/source-linked)"
	template, err := service.PullRequestTemplate(ctx, order, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	prepareSubmissionTest(service)
	if _, err = service.SubmitForReview(ctx, order, "implementer", submissionTestHead(service)); err != nil {
		t.Fatalf("submission refused: %v", err)
	}
	for name, body := range map[string]string{"template": template.Body, "reconciled": reconciled} {
		if !strings.Contains(body, link) || strings.Count(body, "Closes #") != 1 || !strings.Contains(body, "Closes #7") {
			t.Fatalf("%s body=%q", name, body)
		}
	}
}

func TestSubmitForReviewAdvancesStaleRefreshHead(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "stale-refresh", Workspace: "test", Repo: "app", Title: "Fix", Branch: "conveyor/stale-refresh", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkTaskApprovalStale(ctx, task.ID, "approved-head", "conflict-fix-head", config.RefreshReviewDelta, "merge-conflict"); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "stale-refresh-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "implementer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-refresh"), OwnerUserID: "usr-refresh", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			return nil
		},
		ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
			return githubtrigger.ReviewTarget{Number: 7, HeadSHA: "panel-fix-head"}, nil
		}}
	prepareSubmissionTest(service)
	if _, err := service.SubmitForReview(ctx, job.ID, "implementer", submissionTestHead(service)); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil || !updated.ApprovalStale || updated.RefreshBaselineSHA != "approved-head" || updated.RefreshHeadSHA != "panel-fix-head" {
		t.Fatalf("task = %+v err=%v", updated, err)
	}
	if n, countErr := st.CountEvents(ctx, task.ID, "review.refresh_head_advanced"); countErr != nil || n != 1 {
		t.Fatalf("advance events=%d err=%v", n, countErr)
	}
	// The next refresh round must contract the newly pushed head, not the
	// head recorded when the approval went stale (design-git-delivery).
	minimum := store.ReviewSeatMinimum(updated.SetupContract, len(cfg.Review.Seats))
	_, orders, err := dispatch.BuildReviewRound(cfg, updated, cfg.Routing.Stages["review"], 2, minimum, minimum)
	if err != nil || len(orders) == 0 {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	for _, order := range orders {
		if order.ReviewKind != "refresh" || order.BaselineSHA != "approved-head" || order.HeadSHA != "panel-fix-head" {
			t.Fatalf("refresh order contract = %+v", order)
		}
	}
}

// TestPreReviewConflictFixSubmissionKeepsRefreshBaseline submits a conflict
// fix dispatched before review of the refresh head (its baseline is that
// unreviewed head, not the approved head). It is an ordinary refresh
// submission: the approved baseline stays and only the refresh head advances
// (feature-bounded-automatic-recovery AR-4).
func TestPreReviewConflictFixSubmissionKeepsRefreshBaseline(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "pre-review-fix", Workspace: "test", Repo: "app", Title: "Fix", Branch: "conveyor/pre-review-fix", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MarkTaskApprovalStale(ctx, task.ID, "approved-head", "refresh-head", config.RefreshReviewDelta, "head-changed"); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"workspace": "test", "task_id": task.ID, "reason_code": "pre-review-conflict", "approved_head": "approved-head", "new_head": "refresh-head"})}); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "pre-review-fix-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, ReasonCode: "merge-conflict", BaselineSHA: "refresh-head"}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-fixer"), OwnerUserID: "usr-fixer", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
			return githubtrigger.ReviewTarget{Number: 7, HeadSHA: "fix-head"}, nil
		}}
	prepareSubmissionTest(service)
	if _, err := service.SubmitForReview(ctx, job.ID, "fixer", submissionTestHead(service)); err != nil {
		t.Fatal(err)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil || !updated.ApprovalStale || updated.ApprovedHeadSHA != "approved-head" || updated.RefreshBaselineSHA != "approved-head" || updated.RefreshHeadSHA != "fix-head" {
		t.Fatalf("task = %+v err=%v", updated, err)
	}
	if n, countErr := st.CountEvents(ctx, task.ID, "approval.stale"); countErr != nil || n != 1 {
		t.Fatalf("approval.stale events=%d err=%v, want only the original refresh", n, countErr)
	}
	if n, countErr := st.CountEvents(ctx, task.ID, "review.refresh_head_advanced"); countErr != nil || n != 1 {
		t.Fatalf("advance events=%d err=%v", n, countErr)
	}
}

// TestSubmissionEndsCleanRebaseExemption submits an implementation while the
// refresh still holds a clean-rebase exemption. The exemption is proof about
// the recorded rebase alone, so every submission ends it, for a new head and
// for the recorded head submitted again, from an ordinary order and from a
// conflict fix of the approved head (req-review-gates-evidence AC-4.4).
func TestSubmissionEndsCleanRebaseExemption(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, head, reason, baseline, scope string }{
		{"new head", "fix-head", "", "", config.RefreshReviewFull},
		{"same head", "rebased-head", "", "", config.RefreshReviewFull},
		{"conflict fix at a new head", "fix-head", "merge-conflict", "approved-head", config.RefreshReviewDelta},
		{"conflict fix at the same head", "rebased-head", "merge-conflict", "approved-head", config.RefreshReviewFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := tc.head
			ctx := store.WithActor(context.Background(), store.SystemActor())
			st := store.NewMemory()
			task := core.Task{ID: "exempt-" + strings.ReplaceAll(tc.name, " ", "-"), Workspace: "test", Repo: "app", Title: "Fix", Branch: "conveyor/exempt", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
			task.SetupContract.RefreshReview = config.RefreshReviewDelta
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if _, err := st.MarkTaskApprovalStale(ctx, task.ID, "approved-head", "rebased-head", config.RefreshReviewNone, "head-changed"); err != nil {
				t.Fatal(err)
			}
			id := task.ID + "-implement"
			if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement, ReasonCode: tc.reason, BaselineSHA: tc.baseline}); err != nil {
				t.Fatal(err)
			}
			if _, err := storetest.For(st).ClaimWorkOrder(ctx, id, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("usr-fixer"), OwnerUserID: "usr-fixer", Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
			dispatcher := dispatch.New(st, cfg, nil)
			dispatcher.DisableMemoryQueueForTest()
			service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
				ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
					return githubtrigger.ReviewTarget{Number: 7, HeadSHA: head}, nil
				}}
			prepareSubmissionTest(service)
			if _, err := service.SubmitForReview(ctx, id, "fixer", submissionTestHead(service)); err != nil {
				t.Fatal(err)
			}
			updated, err := st.GetTask(ctx, task.ID)
			if err != nil || !updated.ApprovalStale || updated.NextStage != core.StageReview || updated.ApprovedHeadSHA != "approved-head" || updated.RefreshHeadSHA != head || updated.RefreshReviewScope != tc.scope {
				t.Fatalf("task=%+v err=%v, want %s at %s review", updated, err, head, tc.scope)
			}
		})
	}
}

// conflictSubmission is a ReasonCode merge-conflict implement order claimed
// for a task with an older approved round, an unresolved conflict episode,
// its own running implement job, and a newer job that is not the order's.
type conflictSubmission struct {
	ctx        context.Context
	st         store.Store
	cfg        *config.Config
	task       core.Task
	order      core.WorkOrder
	service    *Service
	reads      int
	waits      []time.Duration
	reconciled int
	prHead     func(read int) string
	prBase     string
	// prBody is the pull request body that the lookup answers. The default
	// already links the task, so a dispatched refresh writes nothing.
	prBody string
}

// conflictSubmissionLinked is the managed region of a conflict-submit pull
// request that already links the task.
const conflictSubmissionLinked = "<!-- conveyor:task-link -->\nConveyor task [`conflict-submit`](https://conveyor.example/w/test/tasks/conflict-submit)\n<!-- conveyor:lifecycle-end -->"

func newConflictSubmission(t *testing.T, policy config.PolicyContract, wrap ...func(store.Store) store.Store) *conflictSubmission {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	var st store.Store = store.NewMemory()
	for _, apply := range wrap {
		st = apply(st)
	}
	fixture := &conflictSubmission{ctx: ctx, st: st, prBase: "main", prHead: func(int) string { return "fix-head" },
		prBody: conflictSubmissionLinked}
	task := core.Task{ID: "conflict-submit", Workspace: "test", Repo: "app", Title: "Conflict fix", Branch: "conveyor/conflict-submit", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, SetupContract: policy, ApprovedHeadSHA: "approved-head", ReviewedHeadSHA: "approved-head", CreatedAt: time.Now().Add(-time.Hour)}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	older := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, older); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.Event{
		{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": "approved-head"})},
		{TaskID: task.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"workspace": "test", "task_id": task.ID, "reason_code": "merge-conflict", "approved_head": "approved-head", "new_head": "conflict-head"})},
	} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	job := core.Job{ID: task.ID + "-implement-2", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict", BaselineSHA: "approved-head", CreatedAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	order, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "token", ClaimantID: core.TaskRunClaimantID("usr-fixer"), OwnerUserID: "usr-fixer", Lease: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	newer := core.Job{ID: task.ID + "-verify-9", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
	if err = st.CreateJob(ctx, newer); err != nil {
		t.Fatal(err)
	}
	fixture.cfg = &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	d := dispatch.New(st, fixture.cfg, nil)
	d.DisableMemoryQueueForTest()
	fixture.service = &Service{Store: st, Dispatcher: d, ConfigProvider: func(context.Context) (*config.Config, error) { return fixture.cfg, nil },
		SubmissionPR: func(_ context.Context, _ string, branch string) (githubtrigger.SubmissionPullRequest, error) {
			fixture.reads++
			pr := githubtrigger.SubmissionPullRequest{Number: 1098, URL: "https://github.com/acme/app/pull/1098", Body: fixture.prBody}
			pr.Head.Ref, pr.Head.SHA, pr.Base.Ref, pr.Base.SHA = branch, fixture.prHead(fixture.reads), fixture.prBase, "base-sha"
			return pr, nil
		},
		SubmissionPRWait: func(_ context.Context, delay time.Duration) error {
			fixture.waits = append(fixture.waits, delay)
			return nil
		},
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			fixture.reconciled++
			return nil
		},
	}
	prepareSubmissionTest(fixture.service)
	fixture.task, err = st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.order = order
	return fixture
}

func (f *conflictSubmission) submit(session, head string) (map[string]any, error) {
	return f.service.SubmitForReview(f.ctx, f.order.ID, session, head)
}

func (f *conflictSubmission) jobState(t *testing.T, id string) core.JobState {
	t.Helper()
	jobs, err := f.st.ListJobs(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.ID == id {
			return job.State
		}
	}
	t.Fatalf("job %s missing", id)
	return ""
}

func (f *conflictSubmission) eventCount(t *testing.T) int {
	t.Helper()
	events, err := f.st.ListEvents(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

func (f *conflictSubmission) countKind(t *testing.T, kind string) int {
	t.Helper()
	count, err := f.st.CountEvents(f.ctx, f.task.ID, kind)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// assertUntouched proves a refused submission left the claim, job, task, and
// history exactly as they were.
func (f *conflictSubmission) assertUntouched(t *testing.T, events int, state core.TaskState) {
	t.Helper()
	order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
	if err != nil || order.State != core.WorkOrderClaimed || order.SessionID != "fixer" || order.HeadSHA != "" {
		t.Fatalf("order=%+v err=%v", order, err)
	}
	if got := f.jobState(t, f.order.JobID); got != core.JobRunning {
		t.Fatalf("implement job state=%s", got)
	}
	if got := f.eventCount(t); got != events {
		t.Fatalf("events before=%d after=%d", events, got)
	}
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil || task.State != state || f.reconciled != 0 {
		t.Fatalf("task=%+v reconciled=%d err=%v", task, f.reconciled, err)
	}
}

func TestConflictFixSubmissionRetriesLaggingPullRequestHead(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	f.prHead = func(read int) string {
		if read < 3 {
			return "conflict-head"
		}
		return "fix-head"
	}
	result, err := f.submit("fixer", "fix-head")
	if err != nil {
		t.Fatal(err)
	}
	if f.reads != 3 || !reflect.DeepEqual(f.waits, []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}) || result["pr_url"] != "https://github.com/acme/app/pull/1098" {
		t.Fatalf("reads=%d waits=%v result=%v", f.reads, f.waits, result)
	}
	order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
	if err != nil || order.State != core.WorkOrderSubmitted || order.HeadSHA != "fix-head" {
		t.Fatalf("order=%+v err=%v", order, err)
	}
	// The order's own job completes even though a newer job is the task's
	// latest; the newer job is untouched.
	if f.jobState(t, f.order.JobID) != core.JobDone || f.jobState(t, f.task.ID+"-verify-9") != core.JobPending {
		t.Fatalf("implement=%s newer=%s", f.jobState(t, f.order.JobID), f.jobState(t, f.task.ID+"-verify-9"))
	}
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil || task.State != core.TaskQueued || task.NextStage != core.StageReview || !task.ApprovalStale || task.RefreshBaselineSHA != "approved-head" || task.RefreshHeadSHA != "fix-head" || task.RefreshReviewScope != config.RefreshReviewDelta {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	if f.countKind(t, "approval.stale") != 1 || f.countKind(t, "pull_request.opened") != 1 {
		t.Fatalf("stale=%d opened=%d", f.countKind(t, "approval.stale"), f.countKind(t, "pull_request.opened"))
	}
}

func TestConflictFixSubmissionPullRequestRefusals(t *testing.T) {
	for _, test := range []struct {
		name   string
		head   func(int) string
		base   string
		lookup func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error)
		wait   func(context.Context, time.Duration) error
		want   string
		code   string
		reads  int
		waits  []time.Duration
	}{
		{name: "permanent mismatch", head: func(int) string { return "conflict-head" }, want: "pull_request_head_mismatch: branch conveyor/conflict-submit expected head fix-head observed head conflict-head", code: "pull_request_head_mismatch", reads: 6, waits: submissionPRHeadBackoff},
		{name: "wrong base", base: "release", want: "pull_request_base_mismatch", code: "pull_request_base_mismatch", reads: 1},
		{name: "wrong base and head", head: func(int) string { return "conflict-head" }, base: "release", want: "pull_request_head_mismatch", code: "pull_request_head_mismatch", reads: 1},
		{name: "missing pull request", lookup: func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
			return githubtrigger.SubmissionPullRequest{}, nil
		}, want: "pull_request_missing", code: "pull_request_missing", reads: 0},
		{name: "forge failure", lookup: func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
			return githubtrigger.SubmissionPullRequest{}, errors.New("forge unavailable")
		}, want: "read pull request for branch conveyor/conflict-submit expected head fix-head: forge unavailable", code: "pr_read", reads: 0},
		{name: "cancelled wait", head: func(int) string { return "conflict-head" }, wait: func(context.Context, time.Duration) error { return context.Canceled }, want: "context canceled", code: "pr_head_wait", reads: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newConflictSubmission(t, config.PolicyContract{})
			if test.head != nil {
				f.prHead = test.head
			}
			if test.base != "" {
				f.prBase = test.base
			}
			if test.lookup != nil {
				f.service.SubmissionPR = test.lookup
			}
			if test.wait != nil {
				f.service.SubmissionPRWait = test.wait
			}
			events := f.eventCount(t)
			_, err := f.submit("fixer", "fix-head")
			// The forge text stays in the cause and never in the message
			// (req-refusal-next-step AC-1.1; feature-refusal-next-step).
			if err == nil || !strings.Contains(refusalCauseText(err), test.want) || refusalCode(err) != test.code ||
				(test.code == "pr_read" && strings.Contains(err.Error(), "forge unavailable")) {
				t.Fatalf("err=%v want %q", err, test.want)
			}
			if f.reads != test.reads || len(f.waits) != len(test.waits) || (len(test.waits) > 0 && !reflect.DeepEqual(f.waits, test.waits)) {
				t.Fatalf("reads=%d waits=%v", f.reads, f.waits)
			}
			f.assertUntouched(t, events, core.TaskRunning)
		})
	}
	var total time.Duration
	for _, delay := range submissionPRHeadBackoff {
		total += delay
	}
	if len(submissionPRHeadBackoff)+1 != 6 || total != 3100*time.Millisecond {
		t.Fatalf("backoff=%v total=%s", submissionPRHeadBackoff, total)
	}
}

func TestConflictFixSubmissionRealWaitHonorsCancellation(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	f.service.SubmissionPRWait = nil
	f.prHead = func(int) string { return "conflict-head" }
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	events := f.eventCount(t)
	if _, err := f.service.SubmitForReview(ctx, f.order.ID, "fixer", "fix-head"); !errors.Is(err, context.Canceled) || f.reads != 1 {
		t.Fatalf("err=%v reads=%d", err, f.reads)
	}
	f.assertUntouched(t, events, core.TaskRunning)
}

func TestConflictFixSubmissionRefusedBeforeSideEffectsWhenTaskLeftRunning(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	// The incident: the readiness sweep moved the task running→queued while the
	// conflict-fix order was still claimed, without a refresh for this head.
	if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskRecoverRefresh, NextStage: core.StageReview, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	events := f.eventCount(t)
	_, err := f.submit("fixer", "fix-head")
	if err == nil || !strings.Contains(err.Error(), "submission refused before side effects") || !strings.Contains(err.Error(), "stage.advance") {
		t.Fatalf("err=%v", err)
	}
	if f.reads != 0 {
		t.Fatalf("pull request read before admission: %d", f.reads)
	}
	f.assertUntouched(t, events, core.TaskQueued)
}

func TestConflictFixSubmissionRequiresItsOwnRunningJob(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	job := core.Job{ID: f.order.JobID, TaskID: f.task.ID, Stage: core.StageImplement, State: core.JobFailed, EndedAt: time.Now()}
	if err := f.st.UpdateJob(f.ctx, job); err != nil {
		t.Fatal(err)
	}
	events := f.eventCount(t)
	if _, err := f.submit("fixer", "fix-head"); err == nil || !strings.Contains(err.Error(), "submission requires a running job") || f.reads != 0 {
		t.Fatalf("err=%v reads=%d", err, f.reads)
	}
	if got := f.eventCount(t); got != events || f.reconciled != 0 {
		t.Fatalf("events before=%d after=%d reconciled=%d", events, got, f.reconciled)
	}
	order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
	if err != nil || order.State != core.WorkOrderClaimed {
		t.Fatalf("order=%+v err=%v", order, err)
	}
}

// dispatchExistingRefresh reproduces what the pre-fix sweep did while the
// order was claimed: stale approval for the pushed head, running→queued, and
// a refresh round (or verify order) contracting that head.
func (f *conflictSubmission) dispatchExistingRefresh(t *testing.T, head, scope string) {
	t.Helper()
	if _, err := f.st.MarkTaskApprovalStale(f.ctx, f.task.ID, "approved-head", head, scope, "head-changed"); err != nil {
		t.Fatal(err)
	}
	stage := core.StageReview
	if f.task.SetupContract.VerifyStage {
		stage = core.StageVerify
	}
	if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskRecoverRefresh, NextStage: stage, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stage == core.StageVerify {
		job := core.Job{ID: task.ID + "-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
		order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: core.VerifyStageHead(task), BaselineSHA: task.RefreshBaselineSHA, ReviewScope: task.RefreshReviewScope, CreatedAt: time.Now()}
		if _, err = storetest.For(f.st).CreateStageWorkOrder(f.ctx, job, order); err != nil {
			t.Fatal(err)
		}
		return
	}
	minimum := store.ReviewSeatMinimum(task.SetupContract, len(f.cfg.Review.Seats))
	jobs, orders, err := dispatch.BuildReviewRound(f.cfg, task, f.cfg.Routing.Stages["review"], 2, minimum, minimum)
	if err != nil {
		t.Fatal(err)
	}
	if err = storetest.For(f.st).CreateReviewRound(f.ctx, task.ID, jobs, orders); err != nil {
		t.Fatal(err)
	}
}

func TestConflictFixSubmissionCompletesOnceWhenRefreshAlreadyDispatched(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy config.PolicyContract
		scope  string
		stage  core.Stage
	}{
		{name: "delta review", scope: config.RefreshReviewDelta, stage: core.StageReview},
		{name: "none policy raised to delta", policy: config.PolicyContract{RefreshReview: config.RefreshReviewNone}, scope: config.RefreshReviewDelta, stage: core.StageReview},
		{name: "full policy", policy: config.PolicyContract{RefreshReview: config.RefreshReviewFull}, scope: config.RefreshReviewFull, stage: core.StageReview},
		{name: "frozen verify stage", policy: config.PolicyContract{VerifyStage: true}, scope: config.RefreshReviewDelta, stage: core.StageVerify},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newConflictSubmission(t, test.policy)
			f.dispatchExistingRefresh(t, "fix-head", test.scope)
			ordersBefore, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			staleBefore := f.countKind(t, "approval.stale")
			result, err := f.submit("fixer", "fix-head")
			if err != nil {
				t.Fatal(err)
			}
			if result["refresh_already_dispatched"] != true || f.reconciled != 0 {
				t.Fatalf("result=%v reconciled=%d", result, f.reconciled)
			}
			if test.stage == core.StageVerify && result["next_stage"] != core.StageVerify {
				t.Fatalf("verify routing result=%v", result)
			}
			if test.stage == core.StageReview && result["review_round"] != 2 {
				t.Fatalf("review round result=%v", result)
			}
			order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
			if err != nil || order.State != core.WorkOrderSubmitted || order.HeadSHA != "fix-head" || f.jobState(t, f.order.JobID) != core.JobDone {
				t.Fatalf("order=%+v job=%s err=%v", order, f.jobState(t, f.order.JobID), err)
			}
			ordersAfter, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
			if err != nil || len(ordersAfter) != len(ordersBefore) {
				t.Fatalf("orders before=%d after=%d err=%v", len(ordersBefore), len(ordersAfter), err)
			}
			task, err := f.st.GetTask(f.ctx, f.task.ID)
			if err != nil || task.State != core.TaskQueued || task.NextStage != test.stage || task.RefreshHeadSHA != "fix-head" || task.RefreshReviewScope != test.scope {
				t.Fatalf("task=%+v err=%v", task, err)
			}
			if f.countKind(t, "approval.stale") != staleBefore || f.countKind(t, "pull_request.opened") != 0 || f.countKind(t, "review.refresh_round_created") != 0 {
				t.Fatalf("duplicate effects stale=%d opened=%d", f.countKind(t, "approval.stale"), f.countKind(t, "pull_request.opened"))
			}
			// The same session replays the identical head without any write.
			events := f.eventCount(t)
			replay, err := f.submit("fixer", "fix-head")
			if err != nil || replay["replayed"] != true || f.eventCount(t) != events {
				t.Fatalf("replay=%v err=%v events before=%d after=%d", replay, err, events, f.eventCount(t))
			}
			wantGovernance := core.SubmissionGovernanceResult{Attached: []core.SubmissionGovernanceCandidate{}, Skipped: []core.SubmissionGovernanceCandidate{}}
			if !reflect.DeepEqual(result["governance"], wantGovernance) || !reflect.DeepEqual(replay["governance"], result["governance"]) {
				t.Fatalf("governance first=%#v replay=%#v", result["governance"], replay["governance"])
			}
			// Without a declaration neither result gains review seat keys
			// (feature-review-seat-minimum RS-4).
			for _, shaped := range []map[string]any{result, replay} {
				if _, ok := shaped["review_seats_applied"]; ok {
					t.Fatalf("undeclared refresh result=%v", shaped)
				}
			}
			if _, err = f.service.PullRequestTemplate(f.ctx, f.order.ID, "fixer"); err != nil {
				t.Fatalf("template reread for replay: %v", err)
			}
		})
	}
}

func TestConflictFixSubmissionRefusesUnprovenRefreshAndForeignReplays(t *testing.T) {
	t.Run("unrelated refresh head", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		f.dispatchExistingRefresh(t, "other-head", config.RefreshReviewDelta)
		events := f.eventCount(t)
		if _, err := f.submit("fixer", "fix-head"); err == nil || !strings.Contains(err.Error(), "submission refused before side effects") {
			t.Fatalf("err=%v", err)
		}
		f.assertUntouched(t, events, core.TaskQueued)
	})
	t.Run("narrower than frozen full policy", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{RefreshReview: config.RefreshReviewFull})
		f.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
		events := f.eventCount(t)
		if _, err := f.submit("fixer", "fix-head"); err == nil || !strings.Contains(err.Error(), "submission refused before side effects") {
			t.Fatalf("err=%v", err)
		}
		f.assertUntouched(t, events, core.TaskQueued)
	})
	t.Run("stale approval without refresh orders", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		if _, err := f.st.MarkTaskApprovalStale(f.ctx, f.task.ID, "approved-head", "fix-head", config.RefreshReviewDelta, "head-changed"); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.New(f.st).Perform(f.ctx, f.task.ID, taskops.Command{Kind: core.TaskRecoverRefresh, NextStage: core.StageReview, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		events := f.eventCount(t)
		if _, err := f.submit("fixer", "fix-head"); err == nil || !strings.Contains(err.Error(), "submission refused before side effects") {
			t.Fatalf("err=%v", err)
		}
		f.assertUntouched(t, events, core.TaskQueued)
	})
	t.Run("foreign session and changed head", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		if _, err := f.submit("intruder", "fix-head"); err == nil || !strings.Contains(err.Error(), "another session") {
			t.Fatalf("foreign claimed err=%v", err)
		}
		if _, err := f.submit("fixer", "fix-head"); err != nil {
			t.Fatal(err)
		}
		events := f.eventCount(t)
		for _, call := range []struct{ session, head, want string }{
			{session: "intruder", head: "fix-head", want: "another session"},
			{session: "fixer", head: "later-head", want: "already submitted at head"},
			{session: "fixer", head: "", want: "already submitted at head"},
		} {
			if _, err := f.submit(call.session, call.head); err == nil || !strings.Contains(err.Error(), call.want) {
				t.Fatalf("%+v err=%v", call, err)
			}
		}
		if f.eventCount(t) != events || f.reads != 1 {
			t.Fatalf("refused replays wrote events or read the PR: events %d→%d reads=%d", events, f.eventCount(t), f.reads)
		}
		if _, err := f.service.PullRequestTemplate(f.ctx, f.order.ID, "intruder"); err == nil {
			t.Fatal("foreign session read the submitted template")
		}
	})
	t.Run("expired and cancelled claims", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
		if err != nil {
			t.Fatal(err)
		}
		order.LeaseExpiresAt = time.Now().Add(-time.Second)
		if err = storetest.For(f.st).UpdateWorkOrder(f.ctx, order); err != nil {
			t.Fatal(err)
		}
		if _, err = f.submit("fixer", "fix-head"); err == nil || f.jobState(t, f.order.JobID) == core.JobDone {
			t.Fatalf("expired claim err=%v", err)
		}
		g := newConflictSubmission(t, config.PolicyContract{})
		cancelled, err := g.st.GetWorkOrder(g.ctx, g.order.ID)
		if err != nil {
			t.Fatal(err)
		}
		cancelled.State = core.WorkOrderCancelled
		if err = storetest.For(g.st).UpdateWorkOrder(g.ctx, cancelled, core.WorkOrderCmdCancel); err != nil {
			t.Fatal(err)
		}
		if _, err = g.submit("fixer", "fix-head"); !errors.Is(err, store.ErrWorkOrderCancelled) {
			t.Fatalf("cancelled claim err=%v", err)
		}
	})
	t.Run("submitted order without completed job", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Legacy partial state from the incident: submitted order, running job.
		order.State, order.HeadSHA = core.WorkOrderSubmitted, "fix-head"
		if err = storetest.For(f.st).UpdateWorkOrder(f.ctx, order, core.WorkOrderCmdSubmitForReview); err != nil {
			t.Fatal(err)
		}
		events := f.eventCount(t)
		_, err = f.submit("fixer", "fix-head")
		var incomplete *core.Refusal
		if !errors.As(err, &incomplete) || (incomplete.Code != "submission_job_incomplete" || incomplete.NextStep == nil || incomplete.NextStep.Actor != core.RefusalOperator ||
			incomplete.NextStep.Command != "conveyor task status "+f.task.ID || !errors.Is(err, store.ErrRefusal)) {
			t.Fatalf("job incomplete refusal = %+v", incomplete)
		}
		if err == nil || !strings.Contains(err.Error(), "is not complete") || f.eventCount(t) != events {
			t.Fatalf("err=%v events %d→%d", err, events, f.eventCount(t))
		}
	})
}

// barrierLockStore holds the first task side-effect lock until released, so a
// second caller provably contends for the existing lock.
type barrierLockStore struct {
	store.Store
	once    sync.Once
	held    chan struct{}
	release chan struct{}
}

func (s *barrierLockStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	return s.Store.WithTaskSideEffectLock(ctx, taskID, func(ctx context.Context) error {
		first := false
		s.once.Do(func() {
			first = true
			close(s.held)
		})
		if first {
			<-s.release
		}
		return fn(ctx)
	})
}

func TestConflictFixSubmissionAndReadinessSweepRaceCreateOneRefreshRound(t *testing.T) {
	for _, first := range []string{"sweep", "submit"} {
		t.Run(first+" holds the lock first", func(t *testing.T) {
			barrier := &barrierLockStore{held: make(chan struct{}), release: make(chan struct{})}
			f := newConflictSubmission(t, config.PolicyContract{}, func(st store.Store) store.Store {
				barrier.Store = st
				return barrier
			})
			d := f.service.Dispatcher
			d.ReadCommitChecks = dispatch.NoChecksReportedForTest
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{Number: 1098, State: "open", Mergeable: "MERGEABLE", HeadSHA: "fix-head", URL: "https://github.com/acme/app/pull/1098"}, nil
			}
			merges := 0
			d.RequestMerge = func(context.Context, string, int) error { merges++; return nil }
			sweep := func() error {
				_, err := d.ReconcileMergeReadiness(f.ctx)
				return err
			}
			submit := func() error {
				_, err := f.submit("fixer", "fix-head")
				return err
			}
			calls := map[string]func() error{"sweep": sweep, "submit": submit}
			second := "submit"
			if first == "submit" {
				second = "sweep"
			}
			var wg sync.WaitGroup
			errs := make(chan error, 2)
			wg.Add(2)
			go func() { defer wg.Done(); errs <- calls[first]() }()
			<-barrier.held
			go func() { defer wg.Done(); errs <- calls[second]() }()
			time.Sleep(20 * time.Millisecond)
			close(barrier.release)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("concurrent %s/%s: %v", first, second, err)
				}
			}
			// The queue materializes the submitted refresh; later polls must
			// neither re-mark the approval nor create another round.
			if err := d.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			for poll := 0; poll < 2; poll++ {
				if err := sweep(); err != nil {
					t.Fatalf("poll %d: %v", poll, err)
				}
			}
			orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			refresh := 0
			for _, order := range orders {
				if order.Stage != core.StageReview {
					continue
				}
				refresh++
				if order.ReviewRound != 1 || order.ReviewKind != "refresh" || order.HeadSHA != "fix-head" || order.BaselineSHA != "approved-head" || order.ReviewScope != config.RefreshReviewDelta {
					t.Fatalf("refresh seat contract=%+v", order)
				}
			}
			if refresh != 1 || f.countKind(t, "approval.stale") != 1 || f.countKind(t, "review.refresh_round_created") != 1 || merges != 0 {
				t.Fatalf("refresh seats=%d stale=%d rounds=%d merges=%d", refresh, f.countKind(t, "approval.stale"), f.countKind(t, "review.refresh_round_created"), merges)
			}
			if f.jobState(t, f.order.JobID) != core.JobDone {
				t.Fatalf("implement job=%s", f.jobState(t, f.order.JobID))
			}
			order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
			if err != nil || order.State != core.WorkOrderSubmitted || order.HeadSHA != "fix-head" {
				t.Fatalf("order=%+v err=%v", order, err)
			}
		})
	}
}

// handoffFaultStore fails one post-completion handoff step, after the atomic
// order/job completion has committed.
type handoffFaultStore struct {
	store.Store
	failStale, failAdvanceHead, failStageAdvance bool
}

var errInjectedHandoff = errors.New("injected handoff failure")

func (s *handoffFaultStore) MarkTaskApprovalStale(ctx context.Context, id, approved, head, scope, reason string) (bool, error) {
	if s.failStale {
		return false, errInjectedHandoff
	}
	return s.Store.MarkTaskApprovalStale(ctx, id, approved, head, scope, reason)
}

func (s *handoffFaultStore) AdvanceTaskRefreshHead(ctx context.Context, id, head string) error {
	if s.failAdvanceHead {
		return errInjectedHandoff
	}
	return s.Store.AdvanceTaskRefreshHead(ctx, id, head)
}

func (s *handoffFaultStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if s.failStageAdvance && command.Kind == core.TaskStageAdvance {
		return core.Task{}, errInjectedHandoff
	}
	return s.Store.ApplyTaskCommand(ctx, lease, id, command)
}

// assertPartialSubmissionRefused proves a retry of a partial submission never
// claims the missing handoff and writes nothing.
func assertPartialSubmissionRefused(t *testing.T, st store.Store, ctx context.Context, service *Service, orderID, jobID, session, head string) {
	t.Helper()
	order, err := st.GetWorkOrder(ctx, orderID)
	if err != nil || order.State != core.WorkOrderSubmitted || order.HeadSHA != head {
		t.Fatalf("order/job completion is not atomic with the submitted head: %+v err=%v", order, err)
	}
	jobs, err := st.ListJobs(ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range jobs {
		if job.ID == jobID && job.State != core.JobDone {
			t.Fatalf("submitted order beside job state %s", job.State)
		}
	}
	task, err := st.GetTask(ctx, order.TaskID)
	if err != nil || task.State != core.TaskRunning {
		t.Fatalf("partial submission advanced the task: %+v err=%v", task, err)
	}
	events, err := st.ListEvents(ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		result, err := service.SubmitForReview(ctx, orderID, session, head)
		if err == nil || result != nil || refusalCode(err) != "submission_handoff_missing" || !strings.Contains(refusalCauseText(err), "review handoff was not recorded") {
			t.Fatalf("retry %d of a partial submission result=%v err=%v", attempt, result, err)
		}
	}
	after, err := st.ListEvents(ctx, order.TaskID)
	if err != nil || len(after) != len(events) {
		t.Fatalf("refused replay wrote events %d→%d err=%v", len(events), len(after), err)
	}
}

func TestConflictFixSubmissionReplayRefusesIncompleteHandoff(t *testing.T) {
	for _, test := range []struct {
		name  string
		fault func(*handoffFaultStore)
	}{
		{name: "stale marking fails", fault: func(s *handoffFaultStore) { s.failStale = true }},
		{name: "stage advance fails", fault: func(s *handoffFaultStore) { s.failStageAdvance = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			faults := &handoffFaultStore{}
			f := newConflictSubmission(t, config.PolicyContract{}, func(st store.Store) store.Store {
				faults.Store = st
				return faults
			})
			test.fault(faults)
			if _, err := f.submit("fixer", "fix-head"); !errors.Is(err, errInjectedHandoff) {
				t.Fatalf("injected failure err=%v", err)
			}
			reads := f.reads
			assertPartialSubmissionRefused(t, f.st, f.ctx, f.service, f.order.ID, f.order.JobID, "fixer", "fix-head")
			if f.reads != reads || f.reconciled != 1 {
				t.Fatalf("refused replay read or wrote the PR: reads %d→%d reconciled=%d", reads, f.reads, f.reconciled)
			}
			if test.name == "stage advance fails" && f.countKind(t, "approval.stale") != 1 {
				t.Fatalf("stale mark before the failed advance=%d", f.countKind(t, "approval.stale"))
			}
		})
	}
	t.Run("refresh head advance fails", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
		faults := &handoffFaultStore{Store: store.NewMemory(), failAdvanceHead: true}
		task := core.Task{ID: "stale-advance", Workspace: "test", Repo: "app", Title: "Fix", Branch: "conveyor/stale-advance", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
		if err := faults.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := faults.MarkTaskApprovalStale(ctx, task.ID, "approved-head", "older-fix-head", config.RefreshReviewDelta, "head-changed"); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: task.ID + "-implement-3", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		if err := faults.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(faults).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
		if _, err := storetest.For(faults).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "token", ClaimantID: core.TaskRunClaimantID("usr-fixer"), OwnerUserID: "usr-fixer", Lease: time.Hour}); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
		d := dispatch.New(faults, cfg, nil)
		d.DisableMemoryQueueForTest()
		service := &Service{Store: faults, Dispatcher: d, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
		prepareSubmissionTest(service)
		if _, err := service.SubmitForReview(ctx, job.ID, "fixer", "abc123"); !errors.Is(err, errInjectedHandoff) {
			t.Fatalf("injected failure err=%v", err)
		}
		assertPartialSubmissionRefused(t, faults, ctx, service, job.ID, job.ID, "fixer", "abc123")
	})
}

func TestConflictFixSubmissionReplayAfterCompleteHandoffWritesNothing(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	first, err := f.submit("fixer", "fix-head")
	if err != nil {
		t.Fatal(err)
	}
	events, reads := f.eventCount(t), f.reads
	replay, err := f.submit("fixer", "fix-head")
	if err != nil || replay["replayed"] != true || replay["pr_url"] != first["pr_url"] || replay["refresh_already_dispatched"] != nil {
		t.Fatalf("replay=%v first=%v err=%v", replay, first, err)
	}
	if f.eventCount(t) != events || f.reads != reads || f.reconciled != 1 {
		t.Fatalf("replay wrote state: events %d→%d reads %d→%d reconciled=%d", events, f.eventCount(t), reads, f.reads, f.reconciled)
	}
	// Without a declaration the result keeps its shape
	// (feature-review-seat-minimum RS-4).
	if _, ok := replay["review_seats"]; ok {
		t.Fatalf("undeclared replay=%v", replay)
	}
}

// TestConflictFixSubmissionReviewSeatsReplayWritesNothing proves a forge-backed
// submission persists its declaration and a replay with another count
// reports the recorded one without any write (feature-review-seat-minimum
// RS-4).
func TestConflictFixSubmissionReviewSeatsReplayWritesNothing(t *testing.T) {
	f := newConflictSubmission(t, config.PolicyContract{})
	declared := 2
	first, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.order.ID, "fixer", "fix-head", &declared, nil)
	if err != nil || first["review_seats"] != 2 || first["review_seats_applied"] != true {
		t.Fatalf("first=%v err=%v", first, err)
	}
	declared = 7
	order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
	if err != nil || order.DeclaredReviewSeats == nil || *order.DeclaredReviewSeats != 2 {
		t.Fatalf("order=%+v err=%v", order, err)
	}
	events, reads := f.eventCount(t), f.reads
	other := 5
	replay, err := f.service.SubmitForReviewWithReviewSeats(f.ctx, f.order.ID, "fixer", "fix-head", &other, nil)
	if err != nil || replay["replayed"] != true || replay["review_seats"] != 2 || replay["review_seats_applied"] != true {
		t.Fatalf("replay=%v err=%v", replay, err)
	}
	if f.eventCount(t) != events || f.reads != reads || f.reconciled != 1 {
		t.Fatalf("replay wrote state: events %d→%d reads %d→%d reconciled=%d", events, f.eventCount(t), reads, f.reads, f.reconciled)
	}
	if order, err = f.st.GetWorkOrder(f.ctx, f.order.ID); err != nil || *order.DeclaredReviewSeats != 2 {
		t.Fatalf("replay rewrote the declaration: %+v err=%v", order, err)
	}
}

// supersedeRound records the durable setup-change lineage that
// store.CurrentReviewOrders consumes to retire review orders.
func (f *conflictSubmission) supersedeRound(t *testing.T, round int) {
	t.Helper()
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	superseded := []string{}
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound == round {
			superseded = append(superseded, order.ID)
		}
	}
	if len(superseded) == 0 {
		t.Fatalf("round %d has no review orders", round)
	}
	if err = f.st.AppendEvent(f.ctx, core.Event{TaskID: f.task.ID, Kind: "task.setup.changed", Payload: core.JSONPayload(map[string]any{"request_id": "supersede-round", "review_transition": map[string]any{"superseded_work_order_ids": superseded}})}); err != nil {
		t.Fatal(err)
	}
	current := store.CurrentReviewOrders(orders, func() []core.Event { events, _ := f.st.ListEvents(f.ctx, f.task.ID); return events }())
	for _, order := range current {
		if order.Stage == core.StageReview && order.ReviewRound == round {
			t.Fatalf("round %d order %s still current after supersession", round, order.ID)
		}
	}
}

func TestConflictFixSubmissionRefusesSupersededRefreshRound(t *testing.T) {
	t.Run("submission", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		f.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
		f.supersedeRound(t, 2)
		events := f.eventCount(t)
		if _, err := f.submit("fixer", "fix-head"); err == nil || !strings.Contains(err.Error(), "submission refused before side effects") {
			t.Fatalf("err=%v", err)
		}
		if f.reads != 0 {
			t.Fatalf("superseded refresh read the PR: %d", f.reads)
		}
		f.assertUntouched(t, events, core.TaskQueued)
	})
	t.Run("replay", func(t *testing.T) {
		f := newConflictSubmission(t, config.PolicyContract{})
		f.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
		if result, err := f.submit("fixer", "fix-head"); err != nil || result["refresh_already_dispatched"] != true {
			t.Fatalf("result=%v err=%v", result, err)
		}
		if replay, err := f.submit("fixer", "fix-head"); err != nil || replay["replayed"] != true || replay["refresh_already_dispatched"] != true {
			t.Fatalf("current refresh replay=%v err=%v", replay, err)
		}
		f.supersedeRound(t, 2)
		events := f.eventCount(t)
		if replay, err := f.submit("fixer", "fix-head"); err == nil || replay != nil || refusalCode(err) != "submission_handoff_missing" || !strings.Contains(refusalCauseText(err), "review handoff was not recorded") {
			t.Fatalf("superseded refresh replay=%v err=%v", replay, err)
		}
		if f.eventCount(t) != events || f.reconciled != 0 {
			t.Fatalf("refused replay wrote state: events %d→%d reconciled=%d", events, f.eventCount(t), f.reconciled)
		}
	})
}

func TestSubmitForReviewDisputeEscalationAndAuthorityDriftGuard(t *testing.T) {
	t.Run("dispute escalation parks at finding_dispute and replays", func(t *testing.T) {
		ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
		st := store.NewMemory()
		task := core.Task{
			ID: "task-dispute", Workspace: "test", Repo: "app", Title: "Dispute", Branch: "conveyor/task-dispute", BaseBranch: "main",
			Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: "impl-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
			t.Fatal(err)
		}
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "impl-session", ClientToken: "impl-token", Agent: "codex", Model: "implementer", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "review.round_completed",
			Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "bug", "review_round": 2,
				"reviews": []map[string]any{{"reason_code": "bug", "reviewed_commit_sha": "head-rejected"}},
			}),
		}); err != nil {
			t.Fatal(err)
		}
		service := &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) {
			return &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}, nil
		}}

		if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-rejected", SubmissionOptions{DisputeEscalation: true}); err == nil {
			t.Fatal("expected refusal for empty dispute_rationale")
		}
		if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-other", SubmissionOptions{DisputeEscalation: true, DisputeRationale: "not a bug"}); err == nil {
			t.Fatal("expected refusal for non-rejected head")
		}

		res, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-rejected", SubmissionOptions{
			DisputeEscalation: true,
			DisputeRationale:  "finding misreads invariant",
		})
		if err != nil {
			t.Fatalf("dispute escalation failed: %v", err)
		}
		if res["dispute_escalated"] != true || res["gate_kind"] != string(core.GateKindFindingDispute) {
			t.Fatalf("unexpected result: %+v", res)
		}
		updated, err := st.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindFindingDispute {
			t.Fatalf("task state=%s gate=%s, want awaiting/finding_dispute", updated.State, updated.GateKind)
		}

		replay, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-rejected", SubmissionOptions{
			DisputeEscalation: true,
			DisputeRationale:  "finding misreads invariant",
		})
		if err != nil {
			t.Fatalf("dispute escalation replay failed: %v", err)
		}
		if replay["replayed"] != true || replay["dispute_escalated"] != true {
			t.Fatalf("unexpected replay result: %+v", replay)
		}
	})

	t.Run("authority drift requires fresh verification when verify_stage is false", func(t *testing.T) {
		ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
		st := store.NewMemory()
		task := core.Task{
			ID: "task-drift", Workspace: "test", Repo: "app", Title: "Drift", Branch: "conveyor/task-drift", BaseBranch: "main",
			Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: "impl-drift", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
			t.Fatal(err)
		}
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "impl-session", ClientToken: "impl-token", Agent: "codex", Model: "implementer", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "review.round_completed",
			Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": store.VerificationCodeReviewAuthorityDrift,
				"review_round": 1,
				"reviews":      []map[string]any{{"verdict": "changes_requested", "reason_code": store.VerificationCodeReviewAuthorityDrift, "reviewed_commit_sha": "head-drift"}},
			}),
			At: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		service := &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) {
			return &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}, nil
		}}
		if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-drift", SubmissionOptions{}); err == nil || !strings.Contains(err.Error(), "fresh verification") {
			t.Fatalf("expected fresh verification refusal, got %v", err)
		}
	})

	t.Run("panel round reviews[].reason_code authority drift requires fresh verification", func(t *testing.T) {
		ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
		st := store.NewMemory()
		task := core.Task{
			ID: "task-panel-drift", Workspace: "test", Repo: "app", Title: "Panel Drift", Branch: "conveyor/task-panel-drift", BaseBranch: "main",
			Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: "impl-panel-drift", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
			t.Fatal(err)
		}
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "impl-session", ClientToken: "impl-token", Agent: "codex", Model: "implementer", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "review.round_completed",
			Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "changes_requested", "review_round": 1,
				"reviews": []map[string]any{
					{"verdict": "approve", "reason_code": "ok", "reviewed_commit_sha": "head-panel-drift"},
					{"verdict": "changes_requested", "reason_code": store.VerificationCodeReviewAuthorityDrift, "reviewed_commit_sha": "head-panel-drift"},
				},
			}),
			At: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		service := &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) {
			return &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}, nil
		}}
		if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", "head-panel-drift", SubmissionOptions{}); err == nil || !strings.Contains(err.Error(), "fresh verification") {
			t.Fatalf("expected fresh verification refusal for panel authority drift, got %v", err)
		}
	})

	t.Run("review_head_mismatch round does not block resubmitting same head", func(t *testing.T) {
		ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
		st := store.NewMemory()
		task := core.Task{
			ID: "task-mismatch", Workspace: "test", Repo: "app", Title: "Mismatch", Branch: "conveyor/task-mismatch", BaseBranch: "main",
			Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: "impl-mismatch", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
			t.Fatal(err)
		}
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
			ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "impl-session", ClientToken: "impl-token", Agent: "codex", Model: "implementer", Lease: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", Base: "main"}}}
		dispatcher := dispatch.New(st, cfg, &staticAgent{})
		service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) {
			return cfg, nil
		}}
		prepareSubmissionTest(service)
		headSHA := submissionTestHead(service)
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "review.round_completed",
			Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "review_head_mismatch", "head_sha": headSHA, "review_round": 1,
				"reviews": []map[string]any{{"reason_code": "review_head_mismatch", "reviewed_commit_sha": headSHA}},
			}),
			At: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: task.ID, Kind: "pipeline.bounced",
			Payload: core.JSONPayload(map[string]any{
				"from": "review", "to": "implement", "reason_code": "review_head_mismatch", "source": "mcp-review", "review_round": 1,
			}),
			At: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rejected, ok := store.RejectedSubmissionHead(events); ok {
			t.Fatalf("expected review_head_mismatch to be ignored, got %+v", rejected)
		}
		if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "impl-session", headSHA, SubmissionOptions{}); err != nil {
			t.Fatalf("expected resubmission of same head after review_head_mismatch to succeed, got %v", err)
		}
	})

	t.Run("approving seat drift reason code does not trigger drift guard", func(t *testing.T) {
		events := []core.Event{
			{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"head_sha": "head-1"}), At: time.Now().Add(-2 * time.Minute)},
			{Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "panel_changes_requested", "review_round": 1,
				"reviews": []map[string]any{
					{"verdict": "approve", "reason_code": store.VerificationCodeReviewAuthorityDrift, "reviewed_commit_sha": "head-1"},
					{"verdict": "changes_requested", "reason_code": "bug", "reviewed_commit_sha": "head-1"},
				},
			}), At: time.Now().Add(-time.Minute)},
		}
		rejected, ok := store.RejectedSubmissionHead(events)
		if !ok || rejected.AuthorityDrift || rejected.ReasonCode == store.VerificationCodeReviewAuthorityDrift {
			t.Fatalf("expected non-drift rejection when only approving seat had drift code, got %+v (ok=%v)", rejected, ok)
		}
	})

	t.Run("server-detected authority_drift is recorded independently of reason_code", func(t *testing.T) {
		events := []core.Event{
			{Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "panel_changes_requested", "authority_drift": true, "review_round": 2,
				"reviews": []map[string]any{
					{"verdict": "changes_requested", "reason_code": "bug", "authority_drift": true, "reviewed_commit_sha": "head-2"},
				},
			}), At: time.Now().Add(-time.Minute)},
		}
		rejected, ok := store.RejectedSubmissionHead(events)
		if !ok || !rejected.AuthorityDrift || rejected.ReasonCode != "panel_changes_requested" || rejected.HeadSHA != "head-2" {
			t.Fatalf("expected AuthorityDrift=true with ReasonCode=panel_changes_requested, got %+v (ok=%v)", rejected, ok)
		}
	})

	t.Run("late usage telemetry snapshot does not clear rejection and verification bounce is skipped", func(t *testing.T) {
		events := []core.Event{
			{Kind: "work_order.updated", Payload: core.JSONPayload(core.WorkOrder{ID: "impl-1", Stage: core.StageImplement, State: core.WorkOrderSubmitted, HeadSHA: "head-3"}), At: time.Now().Add(-4 * time.Minute)},
			{Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
				"verdict": "changes_requested", "reason_code": "changes_requested", "review_round": 1,
				"reviews": []map[string]any{{"verdict": "changes_requested", "reason_code": "bug", "reviewed_commit_sha": "head-3"}},
			}), At: time.Now().Add(-3 * time.Minute)},
			{Kind: "work_order.updated", Payload: core.JSONPayload(core.WorkOrder{ID: "impl-1", Stage: core.StageImplement, State: core.WorkOrderSubmitted, HeadSHA: "head-3", UsageReported: true}), At: time.Now().Add(-2 * time.Minute)},
		}
		rejected, ok := store.RejectedSubmissionHead(events)
		if !ok || rejected.HeadSHA != "head-3" {
			t.Fatalf("expected late telemetry snapshot not to clear rejection, got %+v (ok=%v)", rejected, ok)
		}
		verifyBounce := []core.Event{
			{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"head_sha": "head-4"}), At: time.Now().Add(-2 * time.Minute)},
			{Kind: "pipeline.bounced", Payload: core.JSONPayload(map[string]any{"from": "review", "source": "verification", "reason_code": "verification-failed"}), At: time.Now().Add(-time.Minute)},
		}
		if rejected, ok := store.RejectedSubmissionHead(verifyBounce); ok {
			t.Fatalf("expected verification bounce to be skipped, got %+v", rejected)
		}
	})
}

// publicAddressRefusal is the whole refusal of a submission whose public
// address cannot carry the task link.
func publicAddressRefusal(reason string) core.RefusalBody {
	return core.RefusalBody{Error: "submission_public_url",
		Message:   "Conveyor cannot link this pull request to its task because " + reason + ".",
		Unchanged: "This request changed nothing.",
		NextStep: &core.RefusalStep{Actor: core.RefusalOperator,
			Text: "The person who runs the server must set CONVEYOR_PUBLIC_URL on the daemon to a safe public HTTP or HTTPS dashboard address and restart it."}}
}

// submissionRecords is every stored record that a refused submission leaves as
// it was, compared by content and not by count.
type submissionRecords struct {
	docsReadGuardState
	Findings []core.FindingLedgerEntry
}

func readSubmissionRecords(t *testing.T, ctx context.Context, st store.Store, task, head string) submissionRecords {
	t.Helper()
	state := (&docsReadGuardFixture{ctx: ctx, st: st, task: task, head: head}).state(t)
	findings, err := st.ListTaskFindings(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	return submissionRecords{docsReadGuardState: state, Findings: findings}
}

// queueReads counts the task reads of the dispatcher. Every enqueue starts
// with one, so none means that the submission queued no work.
type queueReads struct {
	store.Store
	count int
}

func (q *queueReads) GetTask(ctx context.Context, id string) (core.Task, error) {
	q.count++
	return q.Store.GetTask(ctx, id)
}

// evidenceReads counts the reads that collect verification evidence.
type evidenceReads struct {
	store.Store
	count int
}

func (e *evidenceReads) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	e.count++
	return e.Store.ListArtifactsForLineage(ctx, nodes)
}

// pullRequestPatch is one body or title write as GitHub received it, with the
// state of the submission's order and job at that moment.
type pullRequestPatch struct {
	path   string
	fields map[string]string
	order  core.WorkOrderState
	job    core.JobState
}

// pullRequestPatches records each request that the production reconcile sends
// to GitHub. It decides nothing about a write: it accepts every PATCH, unless
// answer refuses one. Any other request fails the test.
type pullRequestPatches struct {
	requests []pullRequestPatch
	answer   func() *http.Response
}

type pullRequestTransport func(*http.Request) (*http.Response, error)

func (f pullRequestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func forgeAnswer(status int, header map[string]string, body string) *http.Response {
	response := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
	for key, value := range header {
		response.Header.Set(key, value)
	}
	return response
}

// recordPullRequestPatches makes service reconcile through the production
// GitHub client and a workspace App. The transport is shared by the process,
// so a test that uses this never runs in parallel.
func recordPullRequestPatches(t *testing.T, ctx context.Context, service *Service, order string) *pullRequestPatches {
	t.Helper()
	recorder := &pullRequestPatches{}
	original := http.DefaultTransport
	http.DefaultTransport = pullRequestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPatch || r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer "+limitToken {
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL)
			return forgeAnswer(http.StatusNotFound, nil, `{}`), nil
		}
		patch := pullRequestPatch{path: r.URL.Path}
		if err := json.NewDecoder(r.Body).Decode(&patch.fields); err != nil {
			t.Errorf("read the PATCH: %v", err)
		}
		current, err := service.Store.GetWorkOrder(ctx, order)
		if err != nil {
			t.Error(err)
		}
		jobs, err := service.Store.ListJobs(ctx, current.TaskID)
		if err != nil {
			t.Error(err)
		}
		for _, job := range jobs {
			if job.ID == current.JobID {
				patch.job = job.State
			}
		}
		patch.order = current.State
		recorder.requests = append(recorder.requests, patch)
		if recorder.answer != nil {
			return recorder.answer(), nil
		}
		return forgeAnswer(http.StatusOK, nil, `{}`), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	workspace, _ := store.WorkspaceFromContext(ctx)
	service.ReconcileSubmissionPR = nil
	service.WorkspaceGitHubApps = documentationAppStore{credential: core.WorkspaceGitHubAppCredential{
		WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{WorkspaceID: workspace, AppID: 41, InstallationID: 12, Connected: true}, PrivateKey: docsReadGuardKey(),
	}}
	service.GitHubApps = &githubtrigger.AppClient{Runner: func(string, string) githubtrigger.AppRunner {
		return func(_ context.Context, args ...string) ([]byte, error) {
			if strings.HasSuffix(args[1], "/access_tokens") {
				return json.Marshal(map[string]any{"token": limitToken, "expires_at": time.Now().Add(30 * time.Minute)})
			}
			return []byte(`[{"repositories":[{"full_name":"acme/app"}]}]`), nil
		}
	}}
	return recorder
}

// A GitHub submission needs a public address that can carry the task link. The
// template and the direct submission refuse without one before any write, and
// the same steps pass once the address is right. A repository without GitHub
// needs no address.
func TestSubmissionPublicAddress(t *testing.T) {
	const valid = "https://conveyor.example/base"
	refusals := []struct{ name, publicURL, reason string }{
		{"missing", "", "CONVEYOR_PUBLIC_URL is not set"},
		{"unsafe in Markdown", "https://conveyor.example/private-sentinel)b", "CONVEYOR_PUBLIC_URL is unsafe in a Markdown link"},
	}
	for _, tc := range refusals {
		t.Run("template/"+tc.name, func(t *testing.T) {
			f := newDocsReadGuard(t, "memory", false)
			evidence := &evidenceReads{Store: f.st}
			f.service.Store, f.service.PublicURL = evidence, tc.publicURL
			before := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head)
			template, err := f.service.PullRequestTemplate(f.ctx, f.order, f.session)
			if err == nil || template != (PullRequestTemplate{}) {
				t.Fatalf("template=%+v err=%v", template, err)
			}
			checkLimitRefusal(t, err, publicAddressRefusal(tc.reason))
			if evidence.count != 0 {
				t.Fatalf("the refusal came after %d evidence reads", evidence.count)
			}
			f.service.PublicURL = valid
			template, err = f.service.PullRequestTemplate(f.ctx, f.order, f.session)
			if link := "Conveyor task [`evidence-task`](" + valid + "/w/demo/tasks/evidence-task)\n"; err != nil || !strings.Contains(template.Body, link) || evidence.count != 1 {
				t.Fatalf("template=%+v err=%v evidence reads=%d", template, err, evidence.count)
			}
			if after := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head); !reflect.DeepEqual(after, before) || len(f.calls) != 0 || f.bodyWrites != 0 {
				t.Fatalf("the template changed records or called GitHub (%q, %d writes):\nbefore %+v\n after %+v", f.calls, f.bodyWrites, before, after)
			}
		})
	}
	for _, tc := range refusals {
		t.Run("direct/"+tc.name, func(t *testing.T) {
			f := newDocsReadGuard(t, "memory", false)
			f.answers("absent", "")
			queue := &queueReads{Store: f.st}
			f.service.Dispatcher.Store, f.service.PublicURL = queue, tc.publicURL
			before := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head)
			result, err := f.submit(f.ctx)
			if err == nil || result != nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			checkLimitRefusal(t, err, publicAddressRefusal(tc.reason))
			if after := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head); !reflect.DeepEqual(after, before) || queue.count != 0 {
				t.Errorf("the refusal changed records or queued work (%d): ratings %+v, events %d->%d", queue.count, after.Ratings, len(before.Events), len(after.Events))
			}
			if len(f.calls) != 0 || f.bodyWrites != 0 {
				t.Fatalf("the refusal asked GitHub: %q and %d writes", f.calls, f.bodyWrites)
			}
			// The corrected address records the rating, the design, the pull
			// request and the completion that the refusal must not leave.
			f.service.PublicURL = valid
			f.passed(t, false, "pr", "paths", "policy:base")
			if queue.count == 0 {
				t.Fatal("the submission queued no work, so the check above proves nothing")
			}
		})
	}
	t.Run("valid address with a path prefix", func(t *testing.T) {
		const linked = "<!-- conveyor:task-link -->\nConveyor task [`source-linked`](" + valid + "/w/test/tasks/source-linked)\n\nCloses #7\n"
		ctx, service, order := newSourceLinkedSubmission(t)
		service.PublicURL = valid + "/"
		template, err := service.PullRequestTemplate(ctx, order, "implementer")
		if err != nil || template.Body != linked {
			t.Fatalf("template body=%q err=%v, want %q", template.Body, err, linked)
		}
		prepareSubmissionTest(service)
		lookup := service.SubmissionPR
		service.SubmissionPR = func(ctx context.Context, repo, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr, lookupErr := lookup(ctx, repo, branch)
			// A working link under another address stays until the write.
			pr.Body = "Why.\n\n" + strings.Replace(linked, valid, "https://old.example", 1) + "<!-- conveyor:lifecycle-end -->\n\nHow I tested it."
			return pr, lookupErr
		}
		patches := recordPullRequestPatches(t, ctx, service, order)
		result, err := service.SubmitForReview(ctx, order, "implementer", submissionTestHead(service))
		if err != nil || result["await_review"] != true {
			t.Fatalf("result=%v err=%v", result, err)
		}
		want := []pullRequestPatch{{path: "/repos/acme/app/pulls/9", fields: map[string]string{"body": "Why.\n\n" + linked + "<!-- conveyor:lifecycle-end -->\n\nHow I tested it."}, order: core.WorkOrderClaimed, job: core.JobRunning}}
		if !reflect.DeepEqual(patches.requests, want) {
			t.Fatalf("writes=%+v\nwant %+v", patches.requests, want)
		}
	})
	for _, tc := range refusals {
		t.Run("dispatched refresh/"+tc.name, func(t *testing.T) {
			f := newDocsReadGuard(t, "memory", true)
			f.answers("absent", "")
			corrected := f.service.PublicURL
			f.service.PublicURL = tc.publicURL
			before := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head)
			f.refused(t, publicAddressRefusal(tc.reason))
			if after := readSubmissionRecords(t, f.ctx, f.st, f.task, f.head); !reflect.DeepEqual(after, before) {
				t.Fatalf("the refusal changed records:\nbefore %+v\n after %+v", before, after)
			}
			f.service.PublicURL = corrected
			f.passed(t, false, "pr", "policy:base")
		})
	}
	t.Run("no GitHub repository", func(t *testing.T) {
		f := newEvidenceSubmissionFixture(t)
		cfg, err := f.service.ConfigProvider(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Repos[0].GitHub = ""
		// The template exists only for GitHub, so its earlier answer stays.
		if _, err = f.service.PullRequestTemplate(f.ctx, f.job.ID, "implementer"); err == nil || err.Error() != "GitHub repository is required for submission" {
			t.Fatalf("template err=%v", err)
		}
		if f.service.PublicURL != "" {
			t.Fatalf("the fixture has the address %q", f.service.PublicURL)
		}
		result, err := f.service.SubmitForReview(f.ctx, f.job.ID, "implementer", strings.Repeat("a", 40))
		if err != nil || result["await_review"] != true || *f.openCalls != 0 {
			t.Fatalf("result=%v err=%v pull request writes=%d", result, err, *f.openCalls)
		}
		refresh := newDocsReadGuard(t, "memory", true)
		refresh.answers("absent", "")
		refresh.cfg.Repos[0].GitHub, refresh.service.PublicURL = "", ""
		refresh.passed(t, false)
	})
	t.Run("task without an identity", func(t *testing.T) {
		cfg := &config.Config{Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}
		service := &Service{PublicURL: valid}
		checkLimitRefusal(t, service.admitTaskLink(cfg, core.Task{ID: "task", Repo: "app"}), core.RefusalBody{Error: "submission_link_identity",
			Message:   "Conveyor cannot link this pull request to its task because the task record has no workspace ID or no task ID.",
			Unchanged: "This request changed nothing.",
			NextStep:  &core.RefusalStep{Actor: core.RefusalOperator, Text: "Check the task and workspace record."}})
		if err := service.admitTaskLink(cfg, core.Task{ID: "task", Workspace: "test", Repo: "app"}); err != nil {
			t.Fatal(err)
		}
	})
}

// A conflict fix whose refresh is already dispatched skips the ordinary body
// update. It repairs a managed task line that is plain, missing or wrong once,
// before the order completes, and writes nothing when that line is right.
func TestRefreshTaskLink(t *testing.T) {
	const (
		link     = "Conveyor task [`conflict-submit`](https://conveyor.example/w/test/tasks/conflict-submit)"
		wrong    = "Conveyor task [`conflict-submit`](https://old.example/w/test/tasks/conflict-submit)"
		plain    = "Conveyor task `conflict-submit`"
		marker   = "<!-- conveyor:task-link -->\n"
		end      = "<!-- conveyor:lifecycle-end -->"
		footer   = "Evidence media remains in Conveyor's task-scoped artifact store. This PR mirror intentionally publishes durable metadata only—no control-plane credentials or private artifact URLs."
		evidence = "<!-- conveyor:verification-evidence -->\n### Verification evidence\n\n"
	)
	start, stop := githubtrigger.VerificationRegionMarkers("test", "conflict-submit")
	verification := start + "\n### Durable verification\n" + stop
	type refresh struct {
		*conflictSubmission
		patches *pullRequestPatches
		// region is the managed region that a repair writes.
		region string
	}
	open := func(t *testing.T, body string) refresh {
		t.Helper()
		f := newConflictSubmission(t, config.PolicyContract{})
		f.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
		f.prBody = body
		artifact, err := f.st.CreateArtifact(f.ctx, core.Artifact{Name: "proof.png", ContentType: "image/png", Role: core.ArtifactRoleVerificationEvidence, TaskID: f.task.ID}, testimage.PNG("refresh proof"))
		if err != nil {
			t.Fatal(err)
		}
		if !artifact.EligibleVerificationEvidence() {
			t.Fatalf("the proof is not eligible evidence: %+v", artifact)
		}
		region := marker + link + "\n\n<!-- conveyor:verification-evidence -->\n**Evidence attached in Conveyor:** `proof.png` (PNG)\n" + end
		return refresh{f, recordPullRequestPatches(t, f.ctx, f.service, f.order.ID), region}
	}
	complete := func(t *testing.T, f refresh, reads int) {
		t.Helper()
		result, err := f.submit("fixer", "fix-head")
		if err != nil || result["refresh_already_dispatched"] != true || f.reads != reads {
			t.Fatalf("result=%v err=%v pull request reads=%d", result, err, f.reads)
		}
		order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
		if err != nil || order.State != core.WorkOrderSubmitted || f.jobState(t, f.order.JobID) != core.JobDone {
			t.Fatalf("order=%+v err=%v", order, err)
		}
	}
	// repaired is the one body-only write, made while the claim was live.
	repaired := func(body string) []pullRequestPatch {
		return []pullRequestPatch{{path: "/repos/acme/app/pulls/1098", fields: map[string]string{"body": body}, order: core.WorkOrderClaimed, job: core.JobRunning}}
	}
	region := func(line string) string { return marker + line + "\n\nSource: \n" + end }

	for _, tc := range []struct {
		name, body string
		// before and after are the text that a repair keeps around the region.
		before, after string
		linked        bool
	}{
		{name: "plain", body: "Why.\n\n" + region(plain) + "\n\nHow I tested it.", before: "Why.\n\n", after: "\n\nHow I tested it."},
		{name: "plain without the end marker", body: "Why.\n\n" + marker + plain + "\n\nSource: mcp\n\nHow I tested it.", before: "Why.\n\n", after: "\n\nHow I tested it."},
		{name: "plain with older evidence and a verification section", body: "Why.\n\n" + marker + plain + "\n\nSource: \n\n" + evidence + "- `old.png`\n\n" + footer + "\n\nHow I tested it.\n\n" + verification,
			before: "Why.\n\n", after: "\n\nHow I tested it.\n\n" + verification},
		{name: "wrong address", body: "Why.\n\n" + region(wrong) + "\n\nHow I tested it.", before: "Why.\n\n", after: "\n\nHow I tested it."},
		{name: "no managed region", body: "Why.", before: "Why.\n\n"},
		{name: "right link only outside the region", body: link + "\n\n" + region(plain) + "\n\n" + link, before: link + "\n\n", after: "\n\n" + link},
		{name: "linked", body: "Why.\n\n" + region(link) + "\n\nHow I tested it.", linked: true},
		{name: "linked without the end marker", body: "Why.\n\n" + marker + link + "\n\nSource: \n\nHow I tested it.", linked: true},
		{name: "linked with older evidence", body: marker + link + "\n\nSource: cli\n\n" + evidence + "- `old.png`\n\n" + footer + "\n" + end, linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := open(t, tc.body)
			complete(t, f, 1)
			if !tc.linked {
				if want := repaired(tc.before + f.region + tc.after); !reflect.DeepEqual(f.patches.requests, want) {
					t.Fatalf("writes=%+v\nwant %+v", f.patches.requests, want)
				}
				return
			}
			if len(f.patches.requests) != 0 {
				t.Fatalf("a linked body was written: %+v", f.patches.requests)
			}
			// The same recorder sees the write of a plain body, and an injected
			// reconcile is not called for a linked one either.
			control := open(t, region(plain))
			complete(t, control, 1)
			if want := repaired(control.region); !reflect.DeepEqual(control.patches.requests, want) {
				t.Fatalf("control writes=%+v\nwant %+v", control.patches.requests, want)
			}
			for body, calls := range map[string]int{tc.body: 0, region(plain): 1} {
				counted := newConflictSubmission(t, config.PolicyContract{})
				counted.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
				counted.prBody = body
				if _, err := counted.submit("fixer", "fix-head"); err != nil || counted.reconciled != calls {
					t.Fatalf("reconcile calls=%d err=%v, want %d", counted.reconciled, err, calls)
				}
			}
		})
	}

	// A read that fails is no proof of a missing link, and a write that fails
	// keeps the claim. Each case then passes with the same claim and head.
	reset := time.Date(2026, 12, 25, 7, 7, 36, 0, time.UTC)
	step := func(code, message string, actor core.RefusalActor, text string) core.RefusalBody {
		return core.RefusalBody{Error: code, Message: message, Unchanged: core.RefusalUnchangedChange, NextStep: &core.RefusalStep{Actor: actor, Text: text}}
	}
	unread := step("refresh_pr_read", "Conveyor cannot read the conflict-fix pull request.", core.RefusalThisAgent, "Check that the conflict-fix pull request exists and GitHub can read it.")
	unwritten := step("pr_body_sync", "Conveyor cannot update the task link in the pull request body.", core.RefusalThisAgent, "Check that Conveyor can update the pull request body.")
	limited := limitBody(t, core.RefusalUnchangedChange, "Submit the same conflict-fix head again.", reset.Format(time.RFC3339))
	message := fmt.Sprintf(`{"message":"%s for %s"}`, limitResponse, limitToken)
	for _, tc := range []struct {
		name string
		want core.RefusalBody
		// read is the answer of the failed lookup, and write of the PATCH.
		read  func() (githubtrigger.SubmissionPullRequest, error)
		write func() *http.Response
	}{
		{name: "failed read", want: unread, read: func() (githubtrigger.SubmissionPullRequest, error) {
			return githubtrigger.SubmissionPullRequest{}, githubtrigger.StatusError(http.StatusNotFound, errors.New(limitResponse))
		}},
		{name: "no open pull request", want: unread, read: func() (githubtrigger.SubmissionPullRequest, error) {
			return githubtrigger.SubmissionPullRequest{}, nil
		}},
		{name: "rate-limited read", want: limited, read: func() (githubtrigger.SubmissionPullRequest, error) {
			return githubtrigger.SubmissionPullRequest{}, githubtrigger.RateLimitedError(reset, errors.New(limitResponse))
		}},
		{name: "refused write", want: unwritten, write: func() *http.Response { return forgeAnswer(http.StatusForbidden, nil, message) }},
		{name: "failed write", want: unwritten, write: func() *http.Response { return forgeAnswer(http.StatusUnprocessableEntity, nil, message) }},
		{name: "rate-limited write", want: limited, write: func() *http.Response {
			return forgeAnswer(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": fmt.Sprint(reset.Unix())}, message)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := open(t, "Why.\n\n"+region(plain))
			lookup, reads := f.service.SubmissionPR, 1
			if tc.read != nil {
				f.service.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) { return tc.read() }
			} else {
				reads = 2
			}
			f.patches.answer = tc.write
			before := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, "fix-head")
			result, err := f.submit("fixer", "fix-head")
			if err == nil || result != nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			checkLimitRefusal(t, err, tc.want)
			if after := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, "fix-head"); !reflect.DeepEqual(after, before) {
				t.Fatalf("the refusal changed records:\nbefore %+v\n after %+v", before, after)
			}
			want := repaired("Why.\n\n" + f.region)
			if tc.write == nil {
				if len(f.patches.requests) != 0 {
					t.Fatalf("a failed read led to the writes %+v", f.patches.requests)
				}
			} else if !reflect.DeepEqual(f.patches.requests, want) {
				t.Fatalf("writes=%+v\nwant %+v", f.patches.requests, want)
			}
			f.service.SubmissionPR, f.patches.answer, f.patches.requests = lookup, nil, nil
			complete(t, f, reads)
			if !reflect.DeepEqual(f.patches.requests, want) {
				t.Fatalf("retry writes=%+v\nwant %+v", f.patches.requests, want)
			}
		})
	}
	t.Run("cancelled write", func(t *testing.T) {
		f := open(t, region(plain))
		ctx, cancel := context.WithCancel(f.ctx)
		f.patches.answer = func() *http.Response {
			cancel()
			return forgeAnswer(http.StatusForbidden, nil, message)
		}
		if _, err := f.service.SubmitForReview(ctx, f.order.ID, "fixer", "fix-head"); !errors.Is(err, context.Canceled) || len(f.patches.requests) != 1 {
			t.Fatalf("err=%v writes=%+v", err, f.patches.requests)
		}
		f.patches.answer = nil
		complete(t, f, 2)
	})
}

// The address check comes after every check of the caller, the order and the
// head, so each of these keeps its earlier answer without an address. A replay
// of a finished submission keeps its receipt, and both ways to end a
// submission in a dispute need the address before they park the task.
func TestSubmissionAddressPrecedence(t *testing.T) {
	// answers submits with the configured address and without one, each on a
	// fresh fixture, and returns both answers.
	answers := func(t *testing.T, prepare func(*testing.T, *conflictSubmission), session, head string) (results [2]map[string]any, errs [2]error) {
		t.Helper()
		for i, publicURL := range []string{"https://conveyor.example", ""} {
			f := newConflictSubmission(t, config.PolicyContract{})
			prepare(t, f)
			f.service.PublicURL = publicURL
			before, reads, writes := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, "fix-head"), f.reads, f.reconciled
			results[i], errs[i] = f.submit(session, head)
			after := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, "fix-head")
			if (publicURL == "" || errs[i] != nil || results[i]["replayed"] == true) && (!reflect.DeepEqual(after, before) || f.reads != reads || f.reconciled != writes) {
				t.Fatalf("address set=%t: the answer %v err=%v came with a write or a GitHub call:\nbefore %+v\n after %+v", publicURL != "", results[i], errs[i], before, after)
			}
		}
		return results, errs
	}
	nothing := func(*testing.T, *conflictSubmission) {}
	submitted := func(t *testing.T, f *conflictSubmission) {
		if _, err := f.submit("fixer", "fix-head"); err != nil {
			t.Fatal(err)
		}
	}
	refreshed := func(t *testing.T, f *conflictSubmission) {
		f.dispatchExistingRefresh(t, "fix-head", config.RefreshReviewDelta)
		submitted(t, f)
	}
	partial := func(t *testing.T, f *conflictSubmission) {
		order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
		if err != nil {
			t.Fatal(err)
		}
		order.State, order.HeadSHA = core.WorkOrderSubmitted, "fix-head"
		if err = storetest.For(f.st).UpdateWorkOrder(f.ctx, order, core.WorkOrderCmdSubmitForReview); err != nil {
			t.Fatal(err)
		}
	}
	for name, prepare := range map[string]func(*testing.T, *conflictSubmission){"submission": submitted, "dispatched refresh": refreshed} {
		t.Run("replay/"+name, func(t *testing.T) {
			results, errs := answers(t, prepare, "fixer", "fix-head")
			if errs[0] != nil || errs[1] != nil || results[1]["replayed"] != true || !reflect.DeepEqual(results[0], results[1]) {
				t.Fatalf("replays %v and %v, errors %v", results[0], results[1], errs)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *conflictSubmission)
		session string
		head    string
		want    string
	}{
		{"another session", nothing, "intruder", "fix-head", "another session"},
		{"blank head", nothing, "fixer", " ", "head_sha is required"},
		{"expired claim", func(t *testing.T, f *conflictSubmission) {
			order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
			if err != nil {
				t.Fatal(err)
			}
			order.LeaseExpiresAt = time.Now().Add(-time.Second)
			if err = storetest.For(f.st).UpdateWorkOrder(f.ctx, order); err != nil {
				t.Fatal(err)
			}
		}, "fixer", "fix-head", "is not claimed"},
		{"cancelled order", func(t *testing.T, f *conflictSubmission) {
			order, err := f.st.GetWorkOrder(f.ctx, f.order.ID)
			if err != nil {
				t.Fatal(err)
			}
			order.State = core.WorkOrderCancelled
			if err = storetest.For(f.st).UpdateWorkOrder(f.ctx, order, core.WorkOrderCmdCancel); err != nil {
				t.Fatal(err)
			}
		}, "fixer", "fix-head", "cancelled"},
		{"finished job", func(t *testing.T, f *conflictSubmission) {
			if err := f.st.UpdateJob(f.ctx, core.Job{ID: f.order.JobID, TaskID: f.task.ID, Stage: core.StageImplement, State: core.JobFailed, EndedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, "fixer", "fix-head", "submission requires a running job"},
		{"replay by another session", submitted, "intruder", "fix-head", "another session"},
		{"replay of another head", submitted, "fixer", "later-head", "already submitted at head"},
		{"replay without a head", submitted, "fixer", "", "already submitted at head"},
		{"replay of a partial submission", partial, "fixer", "fix-head", "is not complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, errs := answers(t, tc.prepare, tc.session, tc.head)
			if errs[0] == nil || errs[1] == nil || errs[0].Error() != errs[1].Error() || !strings.Contains(errs[1].Error(), tc.want) {
				t.Fatalf("configured err=%v\nunset err=%v\nwant %q", errs[0], errs[1], tc.want)
			}
		})
	}
	t.Run("live claim", func(t *testing.T) {
		results, errs := answers(t, nothing, "fixer", "fix-head")
		if errs[0] != nil || results[0]["await_review"] != true || errs[1] == nil {
			t.Fatalf("configured result=%v err=%v, unset err=%v", results[0], errs[0], errs[1])
		}
		checkLimitRefusal(t, errs[1], publicAddressRefusal("CONVEYOR_PUBLIC_URL is not set"))
	})
	disputed := []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "pointer is non-nil by construction"},
		{FindingID: "F-1-1-2", Status: core.FindingDispositionWontFix, Rationale: "advisory only"},
	}
	fixed := []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionFixed, CommitSHA: "abc123", Evidence: "guarded"},
		{FindingID: "F-1-1-2", Status: core.FindingDispositionWontFix, Rationale: "advisory only"},
	}
	for name, opts := range map[string]SubmissionOptions{
		"automatic dispute": {FindingDispositions: disputed},
		"explicit dispute":  {FindingDispositions: disputed, DisputeEscalation: true, DisputeRationale: "pointer is non-nil by construction"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDisputableSubmission(t)
			configured := f.service.PublicURL
			f.service.PublicURL = ""
			before := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, f.head)
			// A head that review already rejected keeps its own answer.
			if _, err := f.service.SubmitForReviewWithOptions(f.ctx, f.order.ID, "impl-2", f.head, SubmissionOptions{FindingDispositions: fixed}); refusalCode(err) != "submitted_head_rejected" {
				t.Fatalf("rejected head err=%v", err)
			}
			result, err := f.service.SubmitForReviewWithOptions(f.ctx, f.order.ID, "impl-2", f.head, opts)
			if err == nil || result != nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			checkLimitRefusal(t, err, publicAddressRefusal("CONVEYOR_PUBLIC_URL is not set"))
			if after := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, f.head); !reflect.DeepEqual(after, before) {
				t.Fatalf("the refusal changed records:\nbefore %+v\n after %+v", before, after)
			}
			f.service.PublicURL = configured
			result, err = f.service.SubmitForReviewWithOptions(f.ctx, f.order.ID, "impl-2", f.head, opts)
			if err != nil || result["dispute_escalated"] != true {
				t.Fatalf("result=%v err=%v", result, err)
			}
			after := readSubmissionRecords(t, f.ctx, f.st, f.task.ID, f.head)
			if after.Task.State != core.TaskAwaiting || after.Task.GateKind != core.GateKindFindingDispute || after.Findings[0].Status != core.FindingLedgerDisputed || len(after.Events) <= len(before.Events) {
				t.Fatalf("task=%+v findings=%+v", after.Task, after.Findings)
			}
			f.service.PublicURL = ""
			replay, err := f.service.SubmitForReviewWithOptions(f.ctx, f.order.ID, "impl-2", f.head, opts)
			if err != nil || replay["replayed"] != true || replay["dispute_escalated"] != true || !reflect.DeepEqual(readSubmissionRecords(t, f.ctx, f.st, f.task.ID, f.head), after) {
				t.Fatalf("replay=%v err=%v", replay, err)
			}
		})
	}
}

// newNotesSubmission is a claimed implementation order on a task without a
// GitHub repository, with a service that dispatches MCP review after
// submission.
func newNotesSubmission(t *testing.T, taskID string) (context.Context, *Service, store.Store, core.WorkOrder) {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(context.Background(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
	st := store.NewMemory()
	task := core.Task{ID: taskID, Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/" + taskID, BaseBranch: "main", Level: core.L0, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: taskID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, ModelTier: "implementer", StartedAt: time.Now()}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "implement-session", ClientToken: "implement-token", Agent: "claude-code", Model: "implementer", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "test", MaxBounces: 2, Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"review": {Execution: config.ExecutionMCP, Timeout: time.Minute},
	}}}
	dispatcher := dispatch.New(st, cfg, &staticAgent{})
	dispatcher.Pack = bundle
	service := &Service{Store: st, Dispatcher: dispatcher, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	prepareSubmissionTest(service)
	return ctx, service, st, claimed
}

// queuedReviewOrder creates a queued review seat order for the task, as the
// review round that the submission starts would, without a head of its own,
// so the order reads the task's reviewed head.
func queuedReviewOrder(t *testing.T, ctx context.Context, st store.Store, taskID string) core.WorkOrder {
	t.Helper()
	job := core.Job{ID: taskID + "-review-1-seat-1", TaskID: taskID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: job.ID, TaskID: taskID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	created, err := st.GetWorkOrder(ctx, order.ID)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

// Submission notes are stored with the accepted submission, reach the review
// order of the submitted head outside the freshness snapshot, are kept as
// first recorded when the same session replays at the same head, and never
// reach the implementation order itself.
func TestSubmitForReviewDeliversSubmissionNotesToReview(t *testing.T) {
	t.Parallel()
	ctx, service, st, claimed := newNotesSubmission(t, "task-notes")
	head := submissionTestHead(service)
	notes := "Done criteria:\n1. Notes reach reviewers.\n2. Nothing reaches the pull request."
	result, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "implement-session", head, SubmissionOptions{SubmissionNotes: "\n  " + notes + "  \n"})
	if err != nil {
		t.Fatal(err)
	}
	if result["await_review"] != true {
		t.Fatalf("result = %+v", result)
	}
	review := queuedReviewOrder(t, ctx, st, claimed.TaskID)
	delivered, err := service.GetVisible(ctx, review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if delivered.SubmissionNotes != notes {
		t.Fatalf("review submission_notes=%q, want %q", delivered.SubmissionNotes, notes)
	}
	outbound, err := json.Marshal(delivered.Outbound())
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err = json.Unmarshal(outbound, &wire); err != nil {
		t.Fatal(err)
	}
	var wireNotes string
	if json.Unmarshal(wire["submission_notes"], &wireNotes) != nil || wireNotes != notes {
		t.Fatalf("outbound submission_notes=%s", wire["submission_notes"])
	}
	freshness, err := json.Marshal(delivered.ContextFreshness)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(freshness), "Notes reach reviewers") {
		t.Fatalf("context freshness holds the notes: %s", freshness)
	}

	// A replay by the same session at the same head writes nothing and keeps
	// the recorded notes, whatever notes it sends.
	before, err := st.ListEvents(ctx, claimed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "implement-session", head, SubmissionOptions{SubmissionNotes: "replacement notes"})
	if err != nil {
		t.Fatal(err)
	}
	if replayed["replayed"] != true {
		t.Fatalf("replay result = %+v", replayed)
	}
	after, err := st.ListEvents(ctx, claimed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("replay wrote %d events", len(after)-len(before))
	}
	if delivered, err = service.GetVisible(ctx, review.ID); err != nil || delivered.SubmissionNotes != notes {
		t.Fatalf("review submission_notes after replay=%q err=%v", delivered.SubmissionNotes, err)
	}

	// The implementation order never receives the notes.
	implementation, err := service.GetVisible(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if implementation.SubmissionNotes != "" {
		t.Fatalf("implementation submission_notes=%q", implementation.SubmissionNotes)
	}
}

// A submission without notes, and one whose notes are only whitespace,
// behaves as before notes existed: the submission event holds no
// submission_notes key and the review order has no submission_notes field.
func TestSubmitForReviewWithoutNotesDeliversNone(t *testing.T) {
	t.Parallel()
	for name, notes := range map[string]string{"omitted": "", "blank": " \n\t "} {
		t.Run(name, func(t *testing.T) {
			ctx, service, st, claimed := newNotesSubmission(t, "task-no-notes")
			if _, err := service.SubmitForReviewWithOptions(ctx, claimed.ID, "implement-session", submissionTestHead(service), SubmissionOptions{SubmissionNotes: notes}); err != nil {
				t.Fatal(err)
			}
			events, err := st.ListEvents(ctx, claimed.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if event.Kind == "work_order.updated" && strings.Contains(string(event.Payload), "submission_notes") {
					t.Fatalf("event holds submission_notes: %s", event.Payload)
				}
			}
			review := queuedReviewOrder(t, ctx, st, claimed.TaskID)
			delivered, err := service.GetVisible(ctx, review.ID)
			if err != nil {
				t.Fatal(err)
			}
			outbound, err := json.Marshal(delivered.Outbound())
			if err != nil {
				t.Fatal(err)
			}
			if delivered.SubmissionNotes != "" || strings.Contains(string(outbound), `"submission_notes"`) {
				t.Fatalf("review delivered notes %q", delivered.SubmissionNotes)
			}
		})
	}
}

// Oversized or malformed notes are refused before admission and before any
// write, so the order stays claimed and the same session can submit again.
func TestSubmitForReviewRefusesBadNotesBeforeWrites(t *testing.T) {
	t.Parallel()
	ctx, service, st, claimed := newNotesSubmission(t, "task-bad-notes")
	head := submissionTestHead(service)
	before, err := st.ListEvents(ctx, claimed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for code, notes := range map[string]string{
		"submission_notes_too_long": strings.Repeat("n", store.MaxSubmissionNotesBytes+1),
		"submission_notes_invalid":  "nul \x00 byte",
	} {
		_, err = service.SubmitForReviewWithOptions(ctx, claimed.ID, "implement-session", head, SubmissionOptions{SubmissionNotes: notes})
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != code || refusal.Unchanged != core.RefusalUnchangedChange {
			t.Fatalf("%s: err=%v", code, err)
		}
	}
	after, err := st.ListEvents(ctx, claimed.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	current, err := st.GetWorkOrder(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) || current.State != core.WorkOrderClaimed {
		t.Fatalf("refused notes wrote %d events, order %s", len(after)-len(before), current.State)
	}
	if _, err = service.SubmitForReviewWithOptions(ctx, claimed.ID, "implement-session", head, SubmissionOptions{SubmissionNotes: "short notes"}); err != nil {
		t.Fatalf("submission after refused notes: %v", err)
	}
}

// A review order reads the notes of the head its comparison reads, then its
// own head, then the task's reviewed head. A head-risk order reads its
// subject's head. A plan-risk order and the other stages read none.
func TestSubmissionNotesHead(t *testing.T) {
	t.Parallel()
	task := core.Task{ReviewedHeadSHA: "task-head"}
	comparison := &dispatch.ReviewComparison{HeadSHA: "compared-head"}
	for _, tc := range []struct {
		name   string
		order  core.WorkOrder
		review reviewMaterial
		risk   *RiskContract
		head   string
		ok     bool
	}{
		{"review comparison", core.WorkOrder{Stage: core.StageReview, HeadSHA: "order-head"}, reviewMaterial{comparison: comparison}, nil, "compared-head", true},
		{"review order head", core.WorkOrder{Stage: core.StageReview, HeadSHA: "order-head"}, reviewMaterial{}, nil, "order-head", true},
		{"review task head", core.WorkOrder{Stage: core.StageReview}, reviewMaterial{}, nil, "task-head", true},
		{"head risk", core.WorkOrder{Stage: core.StageRisk, HeadSHA: "order-head"}, reviewMaterial{comparison: comparison}, &RiskContract{Subject: core.RiskOrderSubject{HeadSHA: "risk-head", BaseSHA: "base"}}, "risk-head", true},
		{"plan risk", core.WorkOrder{Stage: core.StageRisk}, reviewMaterial{}, &RiskContract{Subject: core.RiskOrderSubject{PlanVersion: 1}}, "", false},
		{"implement", core.WorkOrder{Stage: core.StageImplement, HeadSHA: "order-head"}, reviewMaterial{}, nil, "", false},
		{"verify", core.WorkOrder{Stage: core.StageVerify, HeadSHA: "order-head"}, reviewMaterial{}, nil, "", false},
	} {
		head, ok := submissionNotesHead(tc.order, task, tc.review, tc.risk)
		if head != tc.head || ok != tc.ok {
			t.Fatalf("%s: head=%q ok=%t, want %q %t", tc.name, head, ok, tc.head, tc.ok)
		}
	}
}
