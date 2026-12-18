package storetest

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runSeatApprovalCoverage(t *testing.T, x Fixture) {
	task, orders := ffRound(t, x, 2, false)
	s1 := ffClaim(t, x, orders[0])
	s2 := ffClaim(t, x, orders[1])

	d1 := ffDecision(orders[0], "approve", s1)
	d1.ReviewedCommitSHA = "h0"
	d1.CoveredPaths = []string{"a.go", "b.go"}
	requireOK(t, ffAccept(x, d1))

	cov, err := x.Backend.ListSeatApprovalCoverage(x.Context, task.ID)
	requireOK(t, err)
	if len(cov) != 1 || cov[0].SeatIndex != 1 || cov[0].ApprovedHeadSHA != "h0" || !reflect.DeepEqual(cov[0].CoveredPaths, []string{"a.go", "b.go"}) {
		t.Fatalf("unexpected coverage after seat 1 approve: %+v", cov)
	}

	d2 := ffDecision(orders[1], "changes_requested", s2)
	d2.ReviewedCommitSHA = "h0"
	d2.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "a.go:10", Problem: "bug", RequestedFix: "fix"}}
	requireOK(t, ffAccept(x, d2))

	// Round 2 after bounce: invalid carried seat (seat 2 has no coverage) must be refused.

	carried := []core.CarriedSeatApproval{{
		SeatIndex:         1,
		ApprovedHeadSHA:   "h0",
		CarriedFromRound:  1,
		ReviewWorkOrderID: orders[0].ID,
		CoveredPaths:      []string{"a.go", "b.go"},
	}}
	// Invalid carried seat (seat 2 has no coverage) must be refused.
	badRes := store.ReviewRoundSeatResolution{
		SeatCount:        2,
		Source:           store.ReviewSeatSourceMinimum,
		MinimumSeatCount: 2,
		FloorSeatCount:   2,
		CarriedSeats:     []core.CarriedSeatApproval{{SeatIndex: 2, ApprovedHeadSHA: "h0", CarriedFromRound: 1}},
	}
	badJob := core.Job{ID: task.ID + "-review-2-seat-1-bad", TaskID: task.ID, Stage: core.StageReview, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	badOrder := core.WorkOrder{ID: badJob.ID, TaskID: task.ID, JobID: badJob.ID, Stage: core.StageReview, ReviewRound: 2, ReviewSeat: 1}
	_, err = taskops.ExecuteWorkOrder(x.Context, x.Backend, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, x.Backend.CreateReviewRoundCommand(x.Context, lease, task.ID, badRes, []core.Job{badJob}, []core.WorkOrder{badOrder})
	})
	if err == nil {
		t.Fatal("expected invalid carried seat without coverage to fail")
	}

	// Valid round 2: seat 1 carried, seat 2 opened.
	res2 := store.ReviewRoundSeatResolution{
		SeatCount:        2,
		Source:           store.ReviewSeatSourceMinimum,
		MinimumSeatCount: 2,
		FloorSeatCount:   2,
		CarriedSeats:     carried,
	}
	now := time.Now().UTC()
	r2Job := core.Job{ID: fmt.Sprintf("%s-review-2-seat-2", task.ID), TaskID: task.ID, Stage: core.StageReview, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	r2Order := core.WorkOrder{
		ID: r2Job.ID, TaskID: task.ID, JobID: r2Job.ID, Stage: core.StageReview,
		ReviewRound: 2, ReviewSeat: 2, ReviewScope: store.ReviewScopeDelta, BaselineSHA: "h0", HeadSHA: "h1",
		ExecutionTimeoutText: "30m", QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now,
	}
	_, err = taskops.ExecuteWorkOrder(x.Context, x.Backend, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, x.Backend.CreateReviewRoundCommand(x.Context, lease, task.ID, res2, []core.Job{r2Job}, []core.WorkOrder{r2Order})
	})
	requireOK(t, err)

	roundSeats, err := x.Backend.ListReviewRoundSeats(x.Context, task.ID)
	requireOK(t, err)
	if len(roundSeats) < 2 || len(roundSeats[1].CarriedSeats) != 1 || roundSeats[1].CarriedSeats[0].SeatIndex != 1 {
		t.Fatalf("expected round 2 carried_seats in ListReviewRoundSeats, got %+v", roundSeats)
	}

	// Seat 2 approves h1 -> round 2 settles as approve!
	s2r2 := ffClaim(t, x, r2Order)
	d2r2 := ffDecision(r2Order, "approve", s2r2)
	d2r2.ReviewedCommitSHA = "h1"
	d2r2.CoveredPaths = []string{"a.go"}
	requireOK(t, ffAccept(x, d2r2))

	gotTask, err := x.Backend.GetTask(x.Context, task.ID)
	requireOK(t, err)
	if gotTask.State != core.TaskApproved || gotTask.ApprovedHeadSHA != "h1" {
		t.Fatalf("expected task approved at h1 with carried seat 1, got state=%s head=%s", gotTask.State, gotTask.ApprovedHeadSHA)
	}

	// Delta approve on seat 1 unions covered_paths; changes_requested deletes seat 1 coverage.
	// Test delta union on a 2-seat task: round 1 seat 1 approves a.go, seat 2 requests changes;
	// round 2 seat 1 delta-approves c.go -> covered_paths unions ["a.go", "c.go"].
	task2, orders2 := ffRound(t, x, 2, false)
	st2a := ffClaim(t, x, orders2[0])
	da := ffDecision(orders2[0], "approve", st2a)
	da.ReviewedCommitSHA = "h0"
	da.CoveredPaths = []string{"a.go"}
	requireOK(t, ffAccept(x, da))
	st2b := ffClaim(t, x, orders2[1])
	db := ffDecision(orders2[1], "changes_requested", st2b)
	db.ReviewedCommitSHA = "h0"
	db.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "c.go:1", Problem: "bug", RequestedFix: "fix"}}
	requireOK(t, ffAccept(x, db))

	// Bounce and delta-approve seat 1 with c.go -> union should be ["a.go", "c.go"].
	r2j := core.Job{ID: fmt.Sprintf("%s-review-2-seat-1", task2.ID), TaskID: task2.ID, Stage: core.StageReview, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	r2o := core.WorkOrder{ID: r2j.ID, TaskID: task2.ID, JobID: r2j.ID, Stage: core.StageReview, ReviewRound: 2, ReviewSeat: 1, ReviewScope: store.ReviewScopeDelta, BaselineSHA: "h0", HeadSHA: "h1", ExecutionTimeoutText: "30m", QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	r2j2 := core.Job{ID: fmt.Sprintf("%s-review-2-seat-2", task2.ID), TaskID: task2.ID, Stage: core.StageReview, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	r2o2 := core.WorkOrder{ID: r2j2.ID, TaskID: task2.ID, JobID: r2j2.ID, Stage: core.StageReview, ReviewRound: 2, ReviewSeat: 2, ReviewScope: store.ReviewScopeDelta, BaselineSHA: "h0", HeadSHA: "h1", ExecutionTimeoutText: "30m", QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	_, err = taskops.ExecuteWorkOrder(x.Context, x.Backend, task2.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, x.Backend.CreateReviewRoundCommand(x.Context, lease, task2.ID, store.ReviewRoundSeatResolution{SeatCount: 2, Source: store.ReviewSeatSourceMinimum, MinimumSeatCount: 2, FloorSeatCount: 2}, []core.Job{r2j, r2j2}, []core.WorkOrder{r2o, r2o2})
	})
	requireOK(t, err)
	st2r2 := ffClaim(t, x, r2o)
	da2 := ffDecision(r2o, "approve", st2r2)
	da2.ReviewedCommitSHA = "h1"
	da2.ReviewScope = store.ReviewScopeDelta
	da2.CoveredPaths = []string{"c.go"}
	requireOK(t, ffAccept(x, da2))

	cov2, err := x.Backend.ListSeatApprovalCoverage(x.Context, task2.ID)
	requireOK(t, err)
	if len(cov2) != 1 || cov2[0].ApprovedHeadSHA != "h1" || !reflect.DeepEqual(cov2[0].CoveredPaths, []string{"a.go", "c.go"}) {
		t.Fatalf("expected unioned covered_paths [a.go c.go] at h1, got %+v", cov2)
	}

	// SubmitImplementationCommand with ResetSeatCoverage clears coverage.
	implJob := core.Job{ID: task2.ID + "-impl-reset", TaskID: task2.ID, Stage: core.StageImplement, Harness: "external-mcp", AuthMode: "byoa", Runner: "external", Confinement: "none", State: core.JobPending}
	implOrder := core.WorkOrder{ID: implJob.ID, TaskID: task2.ID, JobID: implJob.ID, Stage: core.StageImplement, ExecutionTimeoutText: "30m", QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	_, err = taskops.ExecuteWorkOrder(x.Context, x.Backend, task2.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (bool, error) {
		return x.Backend.CreateStageWorkOrderCommand(x.Context, lease, implJob, implOrder)
	})
	requireOK(t, err)
	claimedImpl, err := ClaimWorkOrder(x.Context, x.Backend, implOrder.ID, core.WorkOrderClaim{ClaimantID: ffWorker, SessionID: "impl-sess", ClientToken: "impl-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	claimedImpl.State = core.WorkOrderSubmitted
	claimedImpl.HeadSHA = "h2"
	_, err = taskops.ExecuteWorkOrder(x.Context, x.Backend, task2.ID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return x.Backend.SubmitImplementationCommand(x.Context, lease, store.ImplementationSubmission{Order: claimedImpl, EndedAt: now, ResetSeatCoverage: true})
	})
	requireOK(t, err)

	covAfterReset, err := x.Backend.ListSeatApprovalCoverage(x.Context, task2.ID)
	requireOK(t, err)
	if len(covAfterReset) != 0 {
		t.Fatalf("expected coverage cleared after ResetSeatCoverage, got %+v", covAfterReset)
	}
	_ = config.DefaultWorkOrderQueueTimeout
}
