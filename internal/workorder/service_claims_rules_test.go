package workorder

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// claimRulesStore fails the renewals of a context assembly while renewErr is
// set, and runs duringRead once inside the artifact read that every context
// refresh makes after it has authorized the caller.
type claimRulesStore struct {
	*freshnessFixtureStore
	renewals   int
	renewErr   error
	reads      int
	duringRead func()
}

func (s *claimRulesStore) RenewWorkerClaimCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaimIdentity, duration time.Duration) (core.WorkOrder, error) {
	s.renewals++
	if s.renewErr != nil {
		return core.WorkOrder{}, s.renewErr
	}
	return s.freshnessFixtureStore.RenewWorkerClaimCommand(ctx, lease, id, claim, duration)
}

func (s *claimRulesStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	if during := s.duringRead; during != nil {
		s.duringRead = nil
		s.reads++
		during()
	}
	return s.freshnessFixtureStore.ListArtifactsForLineage(ctx, nodes)
}

func claimRulesService(t *testing.T) (context.Context, *Service, *claimRulesStore, core.WorkOrder) {
	t.Helper()
	ctx, service, fixture, order := freshnessService(t)
	wrapper := &claimRulesStore{freshnessFixtureStore: fixture}
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}
	service.Store = wrapper
	service.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	return ctx, service, wrapper, order
}

// TestClaimRulesAssemblyRenewal returns no contract when the renewal that
// opens the assembly fails (component-work-orders).
func TestClaimRulesAssemblyRenewal(t *testing.T) {
	ctx, service, st, order := claimRulesService(t)
	sentinel := errors.New("renewal store failure")
	st.renewErr = sentinel
	got, err := service.Get(ctx, order.ID, order.SessionID)
	if st.renewals != 1 {
		t.Fatalf("the assembly made %d renewals before its answer, want 1", st.renewals)
	}
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "renew work-order context activity") {
		t.Fatalf("contract error = %v, want the store failure named as renew work-order context activity", err)
	}
	if !reflect.DeepEqual(got, Context{}) {
		t.Fatalf("the failed renewal returned a contract for order %q with a prompt of %d bytes, want none", got.Order.ID, len(got.RolePrompt))
	}

	st.renewErr = nil
	got, err = service.Get(ctx, order.ID, order.SessionID)
	if err != nil || got.Order.ID != order.ID || got.RolePrompt == "" || st.renewals < 2 {
		t.Fatalf("contract after a good renewal = order %q, prompt of %d bytes, %d renewals, err %v; want the full contract", got.Order.ID, len(got.RolePrompt), st.renewals, err)
	}
}

// TestClaimRulesRefreshAttempt changes the claim while a refresh reads, after
// the caller was authorized: the refresh answers for the claim it started
// with or not at all (component-context-freshness).
func TestClaimRulesRefreshAttempt(t *testing.T) {
	release := func(t *testing.T, ctx context.Context, st store.Store, order core.WorkOrder) {
		t.Helper()
		if _, err := storetest.ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: order.SessionID, Reason: "claim rules release", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name    string
		change  func(t *testing.T, ctx context.Context, st store.Store, order core.WorkOrder)
		state   core.WorkOrderState
		attempt bool // the order still holds the attempt the refresh began with
	}{
		{"released", release, core.WorkOrderQueued, false},
		{"released and claimed again by the same session", func(t *testing.T, ctx context.Context, st store.Store, order core.WorkOrder) {
			t.Helper()
			release(t, ctx, st, order)
			if _, err := storetest.RecoverWorkOrder(ctx, st, order.ID, "claim-rules-refresh", time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, err := storetest.ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: order.ClaimantID, SessionID: order.SessionID, ClientToken: "secret", Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
		}, core.WorkOrderClaimed, false},
		{"unchanged", func(*testing.T, context.Context, store.Store, core.WorkOrder) {}, core.WorkOrderClaimed, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			ctx, service, st, order := claimRulesService(t)
			base := st.Store
			st.duringRead = func() {
				row.change(t, ctx, base, order)
				current, err := base.GetWorkOrder(ctx, order.ID)
				if err != nil || current.State != row.state || (current.AttemptID == order.AttemptID) != row.attempt {
					t.Fatalf("during the refresh the order is %s with attempt %q (err %v), want %s and the first attempt %q kept=%t", current.State, current.AttemptID, err, row.state, order.AttemptID, row.attempt)
				}
			}
			got, err := service.RefreshContext(ctx, order.ID, order.SessionID, "")
			if st.reads != 1 {
				t.Fatalf("the change ran %d times, want once inside the refresh", st.reads)
			}
			if row.attempt {
				if err != nil || got.SelectionRevision == "" {
					t.Fatalf("refresh of an unchanged claim = %+v err %v, want a result", got, err)
				}
				return
			}
			if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
				t.Fatalf("the old attempt's refresh returned revision %q with err %v, want ErrWorkOrderClaimUnauthorized", got.SelectionRevision, err)
			}
			if !reflect.DeepEqual(got, core.ContextFreshness{}) {
				t.Fatalf("the refused refresh returned %+v, want no result", got)
			}
		})
	}
}

// TestClaimRulesAwaitStages refuses await_review to a session that holds an
// order of any other stage, and changes nothing (component-work-orders,
// await_review).
func TestClaimRulesAwaitStages(t *testing.T) {
	f := newAwaitFixture(t, "claim-rules-await")
	for _, stage := range []core.Stage{core.StageSpec, core.StageVerify, core.StageReview, core.StageRisk} {
		t.Run(string(stage), func(t *testing.T) {
			task := core.Task{ID: "claim-rules-await-" + string(stage), Workspace: "await-ws", State: core.TaskRunning, NextStage: stage, ReviewedHeadSHA: "head", PolicyVersion: 1, CreatedAt: time.Now()}
			task.SetupContract.VerifyStage = stage == core.StageVerify
			if stage == core.StageRisk {
				task.NextStage = core.StageImplement
				task.SetupContract.Risk = &riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}
			}
			if err := f.base.CreateTask(f.ctx, task); err != nil {
				t.Fatal(err)
			}
			id := task.ID + "-order"
			if stage == core.StageRisk {
				created, err := taskops.ExecuteWorkOrder(f.ctx, f.base, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
					order, _, err := f.base.CreateRiskOrderCommand(f.ctx, lease, store.RiskOrderCreateRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{HeadSHA: "head", BaseSHA: "base"}, ChangedPaths: []string{"a.go"}})
					return order, err
				})
				if err != nil {
					t.Fatal(err)
				}
				id = created.ID
			} else {
				order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: stage, State: core.WorkOrderQueued, HeadSHA: "head", CreatedAt: task.CreatedAt}
				if stage == core.StageReview {
					order.ReviewRound, order.ReviewSeat = 1, 1
				}
				if err := f.base.CreateJob(f.ctx, core.Job{ID: id, TaskID: task.ID, Stage: stage, State: core.JobPending}); err != nil {
					t.Fatal(err)
				}
				if err := storetest.CreateWorkOrder(f.ctx, f.base, order); err != nil {
					t.Fatal(err)
				}
			}
			session := "await-" + string(stage)
			if _, err := storetest.ClaimWorkOrder(f.ctx, f.base, id, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
			record := func() (core.WorkOrder, core.Task, []core.Job, []core.Event) {
				t.Helper()
				order, orderErr := f.base.GetWorkOrder(f.ctx, id)
				current, taskErr := f.base.GetTask(f.ctx, task.ID)
				jobs, jobsErr := f.base.ListJobs(f.ctx, task.ID)
				events, eventsErr := f.base.ListEvents(f.ctx, task.ID)
				if err := errors.Join(orderErr, taskErr, jobsErr, eventsErr); err != nil {
					t.Fatal(err)
				}
				return order, current, jobs, events
			}
			beforeOrder, beforeTask, beforeJobs, beforeEvents := record()
			if held, err := f.svc.ObservableOrder(f.ctx, id, session); err != nil || held.Stage != stage || held.State != core.WorkOrderClaimed {
				t.Fatalf("the session's own %s order = %s %s err %v, want its live claim", stage, held.Stage, held.State, err)
			}
			result, err := f.svc.AwaitReview(f.ctx, id, session, time.Second)
			if err == nil || err.Error() != "await_review requires an implement work order" {
				t.Fatalf("await_review on a %s order: err %v, want \"await_review requires an implement work order\"", stage, err)
			}
			if result != nil {
				t.Fatalf("await_review on a %s order returned %v, want nothing", stage, result)
			}
			afterOrder, afterTask, afterJobs, afterEvents := record()
			if !reflect.DeepEqual(beforeOrder, afterOrder) || !reflect.DeepEqual(beforeTask, afterTask) || !reflect.DeepEqual(beforeJobs, afterJobs) || !reflect.DeepEqual(beforeEvents, afterEvents) {
				t.Fatalf("await_review changed the %s order's records: %d events before, %d after", stage, len(beforeEvents), len(afterEvents))
			}
		})
	}
	// The same service answers the implement order of a settled round.
	f.commit(t, f.order.TaskID, "review.round_completed")
	result, err := f.svc.AwaitReview(f.ctx, f.order.ID, "await-owner", time.Minute)
	if err != nil || result["verdict"] != "approved" {
		t.Fatalf("await_review on the implement order = %v err %v, want its approved round", result, err)
	}
}
