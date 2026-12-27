package dispatch

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

var errReviewReadLost = errors.New("connection lost")

// reviewReadFaultStore fails the next order read or event read of a verdict.
type reviewReadFaultStore struct {
	store.Store
	orderErr, eventsErr error
	failed              int
}

func (s *reviewReadFaultStore) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	if err := s.orderErr; err != nil {
		s.orderErr = nil
		s.failed++
		return core.WorkOrder{}, err
	}
	return s.Store.GetWorkOrder(ctx, id)
}

func (s *reviewReadFaultStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	if err := s.eventsErr; err != nil {
		s.eventsErr = nil
		s.failed++
		return nil, err
	}
	return s.Store.ListCompactEvents(ctx, taskID)
}

// TestVerdictNeedsItsOrderAndReviewedCommitReads fails one read of seat 1's
// verdict in a round of two seats. The verdict must leave no trace, and the
// same verdict must then count for seat 1 only.
func TestVerdictNeedsItsOrderAndReviewedCommitReads(t *testing.T) {
	for _, test := range []struct {
		name                string
		orderErr, eventsErr error
		claimed             bool
	}{
		{name: "claimed order read", orderErr: errReviewReadLost, claimed: true},
		{name: "claimed order missing", orderErr: fmt.Errorf("work order: %w", store.ErrNotFound), claimed: true},
		{name: "claimed event read", eventsErr: errReviewReadLost, claimed: true},
		{name: "unclaimed order read", orderErr: errReviewReadLost},
		{name: "unclaimed event read", eventsErr: errReviewReadLost},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
			base := store.NewMemory()
			now := time.Now().UTC()
			// Neither a merge gate nor a second verdict holds this task, so a
			// round that settles too early approves it.
			task := core.Task{ID: "verdict-reads", Workspace: "test", Repo: "app", Branch: "conveyor/verdict-reads", PolicyVersion: 1, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: now}
			reviewReadOK(t, base.CreateTask(ctx, task))
			reviewReadOK(t, base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"head_sha": "judged-head"})}))
			var jobs []core.Job
			var orders []core.WorkOrder
			for seat := 1; seat <= 2; seat++ {
				id := fmt.Sprintf("%s-review-1-seat-%d", task.ID, seat)
				jobs = append(jobs, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending})
				orders = append(orders, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: seat, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now})
			}
			reviewReadOK(t, storetest.For(base).CreateReviewRound(ctx, task.ID, jobs, orders))
			if test.claimed {
				for i, order := range orders {
					_, err := storetest.For(base).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: order.ID + "-session", ClientToken: order.ID + "-token", Lease: time.Hour})
					reviewReadOK(t, err)
					jobs[i], err = reviewReadJob(ctx, base, order)
					reviewReadOK(t, err)
				}
			}
			faults := &reviewReadFaultStore{Store: base, orderErr: test.orderErr, eventsErr: test.eventsErr}
			d := New(faults, &config.Config{Workspace: "test", MaxBounces: 2}, nil)
			d.DisableMemoryQueueForTest()
			approve := func(seat int) error {
				return d.ApplyExternalReviewPinned(ctx, task, jobs[seat], pipeline.Review{Verdict: "approve", ReasonCode: "approved", Summary: "passes"}, orders[seat].ID, orders[seat].ID+"-session", "reviewer", []core.ServedRequirementContext{}, emptyGovernanceAuthority(), test.claimed)
			}
			want := test.orderErr
			if want == nil {
				want = test.eventsErr
			}
			before, err := base.ListEvents(ctx, task.ID)
			reviewReadOK(t, err)
			if err := approve(0); !errors.Is(err, want) {
				t.Fatalf("verdict after a failed read: err=%v, want %v", err, want)
			}
			if faults.failed != 1 {
				t.Fatalf("failed reads=%d, want 1", faults.failed)
			}
			after, err := base.ListEvents(ctx, task.ID)
			reviewReadOK(t, err)
			if len(after) != len(before) {
				t.Fatalf("a refused verdict recorded %d events", len(after)-len(before))
			}
			requireReviewReadState(t, ctx, base, task.ID, 0, 0)

			reviewReadOK(t, approve(0))
			requireReviewReadState(t, ctx, base, task.ID, 1, 0)
			order, err := base.GetWorkOrder(ctx, orders[0].ID)
			reviewReadOK(t, err)
			if test.claimed && order.State != core.WorkOrderCompleted {
				t.Fatalf("seat 1 order=%s after its accepted verdict", order.State)
			}
		})
	}
}

// requireReviewReadState checks that the task still waits in review with the
// given number of accepted verdicts and settled rounds.
func requireReviewReadState(t *testing.T, ctx context.Context, st store.Store, taskID string, accepted, settled int) {
	t.Helper()
	for kind, want := range map[string]int{"review.completed": accepted, "review.accepted": accepted, "review.round_completed": settled} {
		if got, err := st.CountEvents(ctx, taskID, kind); err != nil || got != want {
			t.Fatalf("%s events=%d err=%v, want %d", kind, got, err, want)
		}
	}
	current, err := st.GetTask(ctx, taskID)
	reviewReadOK(t, err)
	if current.State != core.TaskRunning || current.NextStage != core.StageReview || current.ApprovedHeadSHA != "" {
		t.Fatalf("task=%s/%s head %q, want it to wait in review", current.State, current.NextStage, current.ApprovedHeadSHA)
	}
}

func reviewReadJob(ctx context.Context, st store.Store, order core.WorkOrder) (core.Job, error) {
	jobs, err := st.ListJobs(ctx, order.TaskID)
	if err != nil {
		return core.Job{}, err
	}
	for _, job := range jobs {
		if job.ID == order.JobID {
			return job, nil
		}
	}
	return core.Job{}, store.ErrNotFound
}

func reviewReadOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
