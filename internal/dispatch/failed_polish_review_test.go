package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// failedContextHiddenStore serves the task's orders without the failed context
// that a verify order recorded, and counts the rounds that dispatch creates.
type failedContextHiddenStore struct {
	store.Store
	hide   bool
	rounds int
}

func (s *failedContextHiddenStore) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	orders, err := s.Store.ListWorkOrdersForTasks(ctx, taskIDs)
	for i := range orders {
		if s.hide {
			orders[i].FailedPolishContextID = ""
		}
	}
	return orders, err
}

func (s *failedContextHiddenStore) CreateReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, taskID string, seats store.ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) error {
	s.rounds++
	return s.Store.CreateReviewRoundCommand(ctx, lease, taskID, seats, jobs, orders)
}

func failedPolishDispatcher(t *testing.T, setup func(*core.Task)) (context.Context, *failedContextHiddenStore, *Dispatcher, *storetest.PolishTask) {
	t.Helper()
	return polishDispatcher(t, storetest.NewPolishTask, setup)
}

func polishDispatcher(t *testing.T, create func(*testing.T, storetest.Fixture, func(*core.Task)) *storetest.PolishTask, setup func(*core.Task)) (context.Context, *failedContextHiddenStore, *Dispatcher, *storetest.PolishTask) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "test")
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	polish := create(t, storetest.Fixture{Backend: backend, Context: ctx, Workspace: "test"}, setup)
	observed := &failedContextHiddenStore{Store: backend}
	d := New(observed, &config.Config{
		Workspace: "test", MaxBounces: 3, WorkOrderQueueTimeout: time.Hour,
		Repos: []config.Repo{{Name: "conveyor", Base: "main", GitHub: "acme/conveyor"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"verify":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, TimeoutText: "1h"},
		}},
	}, nil)
	d.DisableMemoryQueueForTest()
	d.ViewPullRequest = nil
	return ctx, observed, d, polish
}

func polishReviewSeats(t *testing.T, ctx context.Context, st store.Store, taskID string, round int) []core.WorkOrder {
	t.Helper()
	orders, err := st.ListTaskWorkOrders(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var seats []core.WorkOrder
	for _, order := range orders {
		if order.Stage == core.StageReview && order.ReviewRound == round {
			seats = append(seats, order)
		}
	}
	return seats
}

func TestFailedPolishDispatch(t *testing.T) {
	// The polished commit dispatches to review only with the failed context
	// that its verify order recorded.
	t.Run("Ready", func(t *testing.T) {
		ctx, st, d, polish := failedPolishDispatcher(t, nil)
		failed := polish.Fail()
		st.hide = true
		if err := d.DispatchNow(ctx, polish.TaskID); err == nil || !strings.Contains(err.Error(), "review requires completed verification") {
			t.Fatalf("dispatch without the failed context: %v", err)
		}
		if seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2); st.rounds != 0 || len(seats) != 0 {
			t.Fatalf("a refused dispatch asked for %d rounds and left seats %+v", st.rounds, seats)
		}
		st.hide = false
		if err := d.DispatchNow(ctx, polish.TaskID); err != nil {
			t.Fatal(err)
		}
		seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2)
		if st.rounds != 1 || len(seats) != 1 {
			t.Fatalf("dispatch asked for %d rounds and left seats %+v, want one seat", st.rounds, seats)
		}
		seat := seats[0]
		if seat.FailedPolishContextID == "" || seat.FailedPolishContextID != failed.FailedPolishContextID || seat.VerificationContextID != failed.FailedPolishContextID || seat.FailedPolishFeedback != failed.FailedPolishFeedback {
			t.Fatalf("seat=%+v, want the failure %s", seat, failed.FailedPolishContextID)
		}
		if seat.HeadSHA != polish.PolishedHead || seat.ReviewScope != store.ReviewScopeDelta || seat.BaselineSHA != polish.ApprovedHead {
			t.Fatalf("seat=%+v, want the comparison from the polish baseline", seat)
		}
	})

	// An earlier success of the same commit stands in for neither a hidden nor
	// a missing failed context, whatever the verify stage setting is. With its
	// failed context, the same commit is reviewed for the failure.
	t.Run("ReadyBesideEarlierSuccess", func(t *testing.T) {
		refused := func(t *testing.T, ctx context.Context, st *failedContextHiddenStore, d *Dispatcher, polish *storetest.PolishTask) {
			t.Helper()
			before, err := st.ListEvents(ctx, polish.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if err = d.DispatchNow(ctx, polish.TaskID); err == nil || !strings.Contains(err.Error(), "review requires completed verification") {
				t.Fatalf("dispatch without the failed context: %v", err)
			}
			after, err := st.ListEvents(ctx, polish.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2); st.rounds != 0 || len(seats) != 0 || len(after) != len(before) {
				t.Fatalf("a refused dispatch asked for %d rounds, left seats %+v and wrote %d events", st.rounds, seats, len(after)-len(before))
			}
		}
		ctx, st, d, polish := polishDispatcher(t, storetest.NewReverifiedPolishTask, nil)
		failed := polish.Fail()
		st.hide = true
		refused(t, ctx, st, d, polish)
		st.hide = false
		if err := d.DispatchNow(ctx, polish.TaskID); err != nil {
			t.Fatal(err)
		}
		if seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2); len(seats) != 1 || seats[0].FailedPolishContextID != failed.FailedPolishContextID || seats[0].VerificationContextID != failed.FailedPolishContextID {
			t.Fatalf("seats=%+v, want one that names the failure %s", seats, failed.FailedPolishContextID)
		}
		for _, verify := range []bool{true, false} {
			ctx, st, d, polish := polishDispatcher(t, storetest.NewReverifiedPolishTask, nil)
			polish.LoseRecord()
			setVerifyStage := func(on bool) {
				t.Helper()
				if _, err := taskops.ExecuteSetupChange(ctx, st.Store, polish.TaskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
					return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: polish.TaskID, RequestID: core.NewTaskID(), Reason: "change verification", Policy: &store.TaskPolicyChange{VerifyStage: &on}})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if !verify {
				setVerifyStage(false)
			}
			refused(t, ctx, st, d, polish)
			if verify {
				continue
			}
			// The last refused attempt parks the task. With verification on
			// again, its recovery has the commit verified, not reviewed.
			for _, step := range []taskops.Command{{Kind: core.TaskDispatchFailFinal, RecoveryStage: core.StageReview, ProjectStages: true}, {Kind: core.TaskRecover, NextStage: core.StageReview, ProjectStages: true}} {
				if step.Kind == core.TaskRecover {
					setVerifyStage(true)
				}
				if _, err := taskops.New(st.Store).Perform(ctx, polish.TaskID, step); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.DispatchNow(ctx, polish.TaskID); err != nil {
				t.Fatal(err)
			}
			orders, err := st.ListTaskWorkOrders(ctx, polish.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			var queued []core.WorkOrder
			for _, order := range orders {
				if order.State == core.WorkOrderQueued {
					queued = append(queued, order)
				}
			}
			if len(queued) != 1 || queued[0].Stage != core.StageVerify || queued[0].HeadSHA != polish.PolishedHead || queued[0].PolishFailureReviewEnabled {
				t.Fatalf("open orders=%+v, want one new verification of %s", queued, polish.PolishedHead)
			}
		}
	})

	// An open risk order of the commit still holds its round.
	t.Run("Risk", func(t *testing.T) {
		one := riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1}
		ctx, st, d, polish := failedPolishDispatcher(t, func(task *core.Task) {
			task.SetupContract.Risk = &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.Table{Low: one, Medium: one, High: one}}
		})
		polish.Fail()
		risk, err := taskops.ExecuteWorkOrder(ctx, st.Store, polish.TaskID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (store.HeadRiskOrderResult, error) {
			return st.EnsureHeadRiskOrderCommand(ctx, lease, store.HeadRiskOrderRequest{TaskID: polish.TaskID, Subject: core.RiskOrderSubject{HeadSHA: polish.PolishedHead, BaseSHA: polish.ApprovedHead}, ChangedPaths: []string{"internal/a.go"}, QueueTimeout: time.Hour})
		})
		if err != nil || !risk.Created {
			t.Fatalf("risk order=%+v err=%v", risk, err)
		}
		if err = d.DispatchNow(ctx, polish.TaskID); err != nil {
			t.Fatal(err)
		}
		if seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2); st.rounds != 0 || len(seats) != 0 {
			t.Fatalf("a held dispatch asked for %d rounds and left seats %+v", st.rounds, seats)
		}
		if _, err = taskops.ExecuteWorkOrder(ctx, st.Store, polish.TaskID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, cancelErr := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: risk.Order.ID, Reason: "test cancel"})
			return order, cancelErr
		}); err != nil {
			t.Fatal(err)
		}
		if err = d.DispatchNow(ctx, polish.TaskID); err != nil {
			t.Fatal(err)
		}
		if seats := polishReviewSeats(t, ctx, st.Store, polish.TaskID, 2); st.rounds != 1 || len(seats) != 1 || seats[0].FailedPolishContextID == "" {
			t.Fatalf("a released dispatch asked for %d rounds and left seats %+v", st.rounds, seats)
		}
	})

	// An approval of the commit before the polish never merges the polished
	// commit: not while its verification runs, not while its failed round is
	// open, not while the record of its failure is missing, and not after its
	// round ends. Each case has its own task and, in
	// the same check delivery, an ordinary accepted review that does merge.
	for _, tc := range []struct {
		name    string
		create  func(*testing.T, storetest.Fixture, func(*core.Task)) *storetest.PolishTask
		prepare func(*testing.T, context.Context, *Dispatcher, store.Store, *storetest.PolishTask)
		stage   core.Stage
	}{
		{"RepairWhileVerificationRuns", storetest.NewPolishTask, func(*testing.T, context.Context, *Dispatcher, store.Store, *storetest.PolishTask) {}, core.StageVerify},
		{"RepairWhileFailedRoundIsOpen", storetest.NewPolishTask, func(t *testing.T, ctx context.Context, d *Dispatcher, st store.Store, polish *storetest.PolishTask) {
			polish.Fail()
			if err := d.DispatchNow(ctx, polish.TaskID); err != nil {
				t.Fatal(err)
			}
			if seats := polishReviewSeats(t, ctx, st, polish.TaskID, 2); len(seats) != 1 {
				t.Fatalf("open round seats=%+v", seats)
			}
		}, core.StageReview},
		{"RepairWithoutFailureRecord", storetest.NewReverifiedPolishTask, func(_ *testing.T, _ context.Context, _ *Dispatcher, _ store.Store, polish *storetest.PolishTask) {
			polish.LoseRecord()
		}, core.StageReview},
		{"RepairAfterFailedRoundEnds", storetest.NewPolishTask, func(t *testing.T, ctx context.Context, d *Dispatcher, st store.Store, polish *storetest.PolishTask) {
			polish.Fail()
			if err := d.DispatchNow(ctx, polish.TaskID); err != nil {
				t.Fatal(err)
			}
			polish.Answer(polishReviewSeats(t, ctx, st, polish.TaskID, 2)[0].ID, "approve")
		}, core.StageImplement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, d, polish := polishDispatcher(t, tc.create, nil)
			tc.prepare(t, ctx, d, st.Store, polish)
			before, err := st.GetTask(ctx, polish.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if before.NextStage != tc.stage || before.ReviewedHeadSHA != polish.PolishedHead || before.MergeApproval {
				t.Fatalf("task=%+v, want the polished commit at %s with the merge gate off", before, tc.stage)
			}
			// The control's last round approved its commit, and its task lost
			// the approved state as an interrupted merge leaves it.
			control := core.Task{ID: "accepted-control", Workspace: "test", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/accepted-control", State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1,
				ApprovedHeadSHA: "accepted-head", ReviewedHeadSHA: "accepted-head", CreatedAt: time.Now().UTC()}
			if err = st.CreateTask(ctx, control); err != nil {
				t.Fatal(err)
			}
			if err = st.AppendEvent(ctx, core.Event{TaskID: control.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": "accepted-head"})}); err != nil {
				t.Fatal(err)
			}
			heads := map[string]string{before.Branch: polish.PolishedHead, control.Branch: "accepted-head"}
			numbers := map[string]int{before.Branch: 1, control.Branch: 2}
			reads, checks, merges := map[string]int{}, map[string]int{}, map[int]int{}
			d.ViewPullRequest = func(_ context.Context, _, branch string) (githubtrigger.PullRequest, error) {
				reads[branch]++
				if merges[numbers[branch]] > 0 {
					return githubtrigger.PullRequest{Number: numbers[branch], State: "closed", Merged: true, HeadSHA: heads[branch]}, nil
				}
				return githubtrigger.PullRequest{Number: numbers[branch], State: "open", Mergeable: "MERGEABLE", HeadSHA: heads[branch]}, nil
			}
			d.ReadCommitChecks = func(ctx context.Context, repo, head string) (githubtrigger.CheckStatus, error) {
				checks[head]++
				return NoChecksReportedForTest(ctx, repo, head)
			}
			d.RequestMerge = func(_ context.Context, _ string, number int) error { merges[number]++; return nil }
			// GitHub would have merged before a later refusal in Conveyor, so
			// the counts are read before either error.
			deliveryErr := d.ApplyChecksDelivery(ctx, "acme/conveyor", "", []string{before.Branch, control.Branch})
			_, sweepErr := d.ReconcileMergeReadiness(ctx)
			if merges[2] != 1 || checks["accepted-head"] == 0 || reads[control.Branch] == 0 {
				t.Fatalf("control merges=%v checks=%v reads=%v, want one merge of the accepted commit", merges, checks, reads)
			}
			if merged, getErr := st.GetTask(ctx, control.ID); getErr != nil || merged.State != core.TaskMerged {
				t.Fatalf("control=%+v err=%v", merged, getErr)
			}
			if merges[1] != 0 || checks[polish.PolishedHead] != 0 || reads[before.Branch] != 0 {
				t.Fatalf("polished commit merges=%d checks=%d reads=%d, want none", merges[1], checks[polish.PolishedHead], reads[before.Branch])
			}
			if deliveryErr != nil || sweepErr != nil {
				t.Fatalf("check delivery err=%v, readiness sweep err=%v", deliveryErr, sweepErr)
			}
			if after, getErr := st.GetTask(ctx, polish.TaskID); getErr != nil || after.State != before.State || after.NextStage != before.NextStage || after.ApprovedHeadSHA != "" {
				t.Fatalf("polished task=%+v err=%v, want it unchanged", after, getErr)
			}
		})
	}
}
