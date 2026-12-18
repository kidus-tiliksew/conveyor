package storetest

import (
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func runAdvisoryPolish(t *testing.T, x Fixture) {
	ctx, st := x.Context, x.Backend

	task := core.Task{
		ID:            "advisory-polish-st",
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		Title:         "Advisory polish conformance",
		Branch:        "conveyor/advisory-polish-st",
		BaseBranch:    "main",
		PolicyVersion: 1,
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		CreatedAt:     time.Now().UTC(),
		SetupContract: config.PolicyContract{
			MaxBounces:               3,
			AdvisoryPolishSkipReview: true,
			AdvisoryPolishMaxLines:   120,
			Review:                   config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		},
	}
	requireOK(t, st.CreateTask(ctx, task))

	job := core.Job{ID: "ap-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, job))
	order := core.WorkOrder{
		ID: "ap-review-r1-s1", TaskID: task.ID, JobID: job.ID, Stage: core.StageReview,
		ReviewRound: 1, ReviewSeat: 1, BaselineSHA: "base-sha", HeadSHA: "head-1",
	}
	requireOK(t, For(st).CreateWorkOrder(ctx, order))
	claimed, err := For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "ap-sess-1",
		ClientToken: "ap-tok-1", OwnerUserID: "usr-ap", Agent: "codex", Model: "reviewer", Lease: time.Minute,
	})
	requireOK(t, err)

	decision := core.ReviewDecision{
		TaskID: task.ID, JobID: job.ID, ReviewWorkOrderID: order.ID, ClaimSession: claimed.SessionID,
		ReviewRound: 1, ReviewSeat: 1, Verdict: "approve", ReasonCode: "approved",
		Summary: "Approved with p3 nit", ReviewedCommitSHA: "head-1", BaselineSHA: "base-sha", HeadSHA: "head-1",
		MaxBounces: 3, PolicyVersion: 1,
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP3,
			Location:     "internal/a.go:12",
			Problem:      "minor nit",
			RequestedFix: "simplify",
		}},
	}
	requireOK(t, For(st).AcceptReviewDecision(ctx, decision))

	got, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if !got.PolishPending || got.State != core.TaskQueued || got.NextStage != core.StageImplement || got.PolishBaselineSHA != "head-1" || got.PolishRound != 1 {
		t.Fatalf("unexpected task after polish offer: %+v", got)
	}

	implJob := core.Job{ID: "ap-impl-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, implJob))
	implOrder := core.WorkOrder{
		ID: "ap-impl-wo-1", TaskID: task.ID, JobID: implJob.ID, Stage: core.StageImplement,
		ReasonCode: core.WorkOrderReasonAdvisoryPolish, BaselineSHA: "head-1", HeadSHA: "head-1",
	}
	requireOK(t, For(st).CreateWorkOrder(ctx, implOrder))
	_, err = For(st).ClaimWorkOrder(ctx, implOrder.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("implementer"), SessionID: "ap-impl-sess-1",
		ClientToken: "ap-impl-tok-1", OwnerUserID: "usr-ap", Agent: "codex", Model: "implementer", Lease: time.Minute,
	})
	requireOK(t, err)

	// Verify CompleteAdvisoryPolishSubmissionCommand (verifyStage=false -> approved)
	fastClosed, err := For(st).CompleteAdvisoryPolishSubmission(ctx, task.ID, "ap-impl-1", "head-2", false)
	requireOK(t, err)
	if fastClosed.State != core.TaskApproved || fastClosed.ApprovedHeadSHA != "head-2" || fastClosed.PolishPending || fastClosed.PolishFastCloseActive {
		t.Fatalf("unexpected task after fast-close: %+v", fastClosed)
	}

	// Verify ClearAdvisoryPolishExemptionCommand sets durable fallback flag
	task2 := core.Task{
		ID:            "advisory-polish-st-2",
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		Title:         "Advisory polish fallback",
		Branch:        "conveyor/advisory-polish-st-2",
		BaseBranch:    "main",
		PolicyVersion: 1,
		State:         core.TaskRunning,
		NextStage:     core.StageImplement,
		CreatedAt:     time.Now().UTC(),
		SetupContract: config.PolicyContract{MaxBounces: 3, AdvisoryPolishSkipReview: true, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}},
	}
	requireOK(t, st.CreateTask(ctx, task2))
	implJob2 := core.Job{ID: "ap-impl-2", TaskID: task2.ID, Stage: core.StageImplement, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, implJob2))
	cleared, err := For(st).ClearAdvisoryPolishExemption(ctx, task2.ID, "ap-impl-2", "head-3", "out_of_scope_path", core.StageReview)
	requireOK(t, err)
	if !cleared.PolishFallbackDelta || cleared.PolishFastCloseActive || cleared.NextStage != core.StageReview {
		t.Fatalf("unexpected task after exemption clear: %+v", cleared)
	}

	events, err := st.ListEvents(ctx, task2.ID)
	requireOK(t, err)
	foundCleared := false
	for _, ev := range events {
		if ev.Kind == "review.advisory_polish_exemption_cleared" {
			foundCleared = true
		}
	}
	if !foundCleared {
		t.Fatalf("expected review.advisory_polish_exemption_cleared event, got %+v", events)
	}
	_ = store.ErrNotFound
}
