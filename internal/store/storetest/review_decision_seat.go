package storetest

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// runReviewDecisionSeat proves that a decision counts only for the round and
// seat of the order it answers. A decision for round 0 needs one review, so it
// would settle a round of two seats on one approval.
func runReviewDecisionSeat(t *testing.T, x Fixture) {
	for _, claimed := range []bool{true, false} {
		name := "UnclaimedDecision"
		if claimed {
			name = "ClaimedDecision"
		}
		t.Run(name, func(t *testing.T) { runDecisionSeatMismatch(t, x, claimed) })
	}
	t.Run("DecisionWithoutOrder", func(t *testing.T) { runDecisionWithoutOrder(t, x) })
}

func runDecisionSeatMismatch(t *testing.T, x Fixture, claimed bool) {
	task, orders := ffRound(t, x, 2, false)
	session := ""
	if claimed {
		session = ffClaim(t, x, orders[0])
	}
	right := ffDecision(orders[0], "approve", session)
	taskBefore, err := x.Backend.GetTask(x.Context, task.ID)
	requireOK(t, err)
	before := ffSnapshot(t, x, task.ID)
	for _, wrong := range []struct {
		name        string
		round, seat int
	}{
		{"no round and no seat", 0, 0},
		{"no round", 0, 1},
		{"another round", 2, 1},
		{"no seat", 1, 0},
		{"another seat", 1, 2},
	} {
		decision := right
		decision.ReviewRound, decision.ReviewSeat = wrong.round, wrong.seat
		if err := ffAccept(x, decision); err == nil || !strings.Contains(err.Error(), "review decision names round") {
			t.Fatalf("%s: err=%v, want the round and seat refusal", wrong.name, err)
		}
		ffRequireUnchanged(t, wrong.name, ffSnapshot(t, x, task.ID), before)
		current, err := x.Backend.GetTask(x.Context, task.ID)
		requireOK(t, err)
		if current.State != taskBefore.State || current.NextStage != taskBefore.NextStage || current.ApprovedHeadSHA != taskBefore.ApprovedHeadSHA {
			t.Fatalf("%s changed the task: got %s/%s head %q", wrong.name, current.State, current.NextStage, current.ApprovedHeadSHA)
		}
	}

	// The same verdict with the order's own round and seat is accepted, and the
	// round still waits for seat 2.
	requireOK(t, ffAccept(x, right))
	if kinds := ffKinds(t, x, task.ID); kinds["review.completed"] != 1 || kinds["review.accepted"] != 1 || kinds["review.round_completed"] != 0 {
		t.Fatalf("after seat 1: %v", kinds)
	}

	// A replay of an accepted verdict stays a repeat, whatever it names.
	accepted := ffSnapshot(t, x, task.ID)
	replay := right
	replay.ReviewRound, replay.ReviewSeat = 0, 0
	requireOK(t, ffAccept(x, replay))
	ffRequireUnchanged(t, "replay", ffSnapshot(t, x, task.ID), accepted)

	session = ""
	if claimed {
		session = ffClaim(t, x, orders[1])
	}
	requireOK(t, ffAccept(x, ffDecision(orders[1], "approve", session)))
	if settlement, count := ffRoundCompleted(t, x, task.ID); count != 1 || settlement.Verdict != "approve" || len(settlement.Reviews) != 2 {
		t.Fatalf("settlement=%+v count=%d", settlement, count)
	}
}

// runDecisionWithoutOrder keeps the path of a review that runs inside
// Conveyor: it has a job and no order, so there is no round or seat to compare.
func runDecisionWithoutOrder(t *testing.T, x Fixture) {
	task := ffTask(t, x, 1, false)
	job := core.Job{ID: task.ID + "-in-process-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}
	requireOK(t, x.Backend.CreateJob(x.Context, job))
	decision := ffDecision(core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID}, "approve", "")
	requireOK(t, ffAccept(x, decision))
	if settlement, count := ffRoundCompleted(t, x, task.ID); count != 1 || settlement.Verdict != "approve" {
		t.Fatalf("settlement=%+v count=%d", settlement, count)
	}
}
