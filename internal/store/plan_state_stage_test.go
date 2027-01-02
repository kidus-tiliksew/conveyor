package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// planActAtomicStageTask files a task with one plan version and a queued order
// for its next stage, or a queued plan order while triage is next.
func planActAtomicStageTask(t *testing.T, ctx context.Context, st Backend, id string, next core.Stage) string {
	t.Helper()
	now := time.Now().UTC()
	task := core.Task{ID: id, Workspace: "demo", Repo: "app", State: core.TaskQueued, NextStage: next, PlanState: core.PlanNeeded, CreatedAt: now,
		SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "first plan", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	stage := next
	if next == core.StageTriage {
		stage = core.StageSpec
	}
	order := core.WorkOrder{ID: id + "-" + string(stage) + "-1", TaskID: id, JobID: id + "-" + string(stage) + "-1", Stage: stage, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: id, Stage: stage, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.ExecuteWorkOrder(ctx, st, id, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
		return struct{}{}, st.CreateWorkOrderCommand(ctx, lease, order)
	}); err != nil {
		t.Fatal(err)
	}
	return order.ID
}

func planActAtomicAttach(ctx context.Context, st Backend, id, requestID string) (AttachPlanResult, error) {
	return taskops.ExecuteSetupChange(ctx, st, id, func(lease taskops.TaskLease) (AttachPlanResult, error) {
		return st.AttachTaskPlanCommand(ctx, lease, AttachPlanRequest{Pause: true, TaskID: id, RequestID: requestID, Reason: "operator plan", Plan: "a plan"})
	})
}

func planActAtomicSetNotRequired(ctx context.Context, st Backend, id, requestID string) (SetupChangeResult, error) {
	to := core.PlanNotRequired
	return taskops.ExecuteSetupChange(ctx, st, id, func(lease taskops.TaskLease) (SetupChangeResult, error) {
		return st.ChangeTaskPolicyCommand(ctx, lease, SetupChangeRequest{TaskID: id, RequestID: requestID, Reason: "small change", Policy: &TaskPolicyChange{PlanState: &to}})
	})
}

// planActAtomicFields reads the identity of each of the store's fields:
// the address of a map or a pointer, and the value of a counter.
func planActAtomicFields(m *memory) map[string]any {
	fields := map[string]any{}
	value := reflect.ValueOf(m).Elem()
	for i := range value.NumField() {
		switch field := value.Field(i); field.Kind() {
		case reflect.Map, reflect.Pointer, reflect.Func:
			fields[value.Type().Field(i).Name] = field.Pointer()
		case reflect.Int64:
			fields[value.Type().Field(i).Name] = field.Int()
		}
	}
	return fields
}

// TestPlanActAtomicStage covers the copy that a plan act of the in-memory
// store runs on.
func TestPlanActAtomicStage(t *testing.T) {
	base := WithWorkspace(WithActor(t.Context(), Actor{ID: UserActorID("usr_stage"), Role: core.ActorUser}), "demo")
	open := func(t *testing.T) (Backend, *memory) {
		t.Helper()
		st := NewVolatileBackend()
		t.Cleanup(st.Close)
		return st, st.(*volatileMemory).memory
	}

	// A job that already holds the plan's risk order ID fails the act at its
	// last step, both inside the lifecycle command and, while triage is next,
	// where the act moves the state alone.
	t.Run("risk", func(t *testing.T) {
		for name, next := range map[string]core.Stage{"command": core.StageSpec, "triage": core.StageTriage} {
			t.Run(name, func(t *testing.T) {
				st, m := open(t)
				id := "risk-" + name
				orderID := planActAtomicStageTask(t, base, st, id, next)
				before, wide := m.planActAtomicRowsLocked(id), m.planActAtomicRowsLocked("")
				injected := 0
				ctx := context.WithValue(base, planActAtomicHookKey{}, planActAtomicHook(func(staged *memory, step planActAtomicStep, cancelled string) error {
					if step == planActAtomicOrderCancelled && cancelled == orderID {
						injected++
						staged.jobs[id] = append(staged.jobs[id], core.Job{ID: core.RiskOrderID(id, 1), TaskID: id, Stage: core.StageRisk})
					}
					return nil
				}))
				if _, err := planActAtomicAttach(ctx, st, id, "attach"); !errors.Is(err, ErrDispatchJobConflict) {
					t.Fatalf("the attach returned %v, want the risk job conflict", err)
				}
				if injected != 1 {
					t.Fatalf("the colliding job was added %d times, want 1", injected)
				}
				requirePlanActAtomicRows(t, "a failed risk order", before, m.planActAtomicRowsLocked(id))
				requirePlanActAtomicRows(t, "a failed risk order (store)", wide, m.planActAtomicRowsLocked(""))
				result, err := planActAtomicAttach(base, st, id, "attach")
				if err != nil || result.PlanVersion != 2 || !slices.Equal(result.CancelledWorkOrders, []string{orderID}) {
					t.Fatalf("the retry = %+v err=%v, want plan version 2", result, err)
				}
				orders, err := st.ListTaskRiskOrders(base, id)
				if err != nil || len(orders) != 1 || orders[0].Order.ID != core.RiskOrderID(id, 1) || orders[0].Subject.PlanVersion != 2 {
					t.Fatalf("risk orders after the retry = %+v err=%v", orders, err)
				}
			})
		}
	})

	// Nobody outside the store sees an event or a notice of an act that fails,
	// neither while the act runs nor after it.
	t.Run("observers", func(t *testing.T) {
		st, m := open(t)
		planActAtomicStageTask(t, base, st, "observed", core.StageSpec)
		var subscriptions []*changes.Subscription
		for _, subscription := range []*changes.Subscription{st.Changes().SubscribeTask("demo", "observed"), st.Changes().Subscribe("demo", changes.Deadline)} {
			t.Cleanup(subscription.Close)
			subscriptions = append(subscriptions, subscription)
		}
		collected, collector := WithOccurrenceCollector(base)
		counter := m.nextEventID
		quiet := func(when string) {
			t.Helper()
			if events := collector.Events(); len(events) != 0 {
				t.Fatalf("%s, the caller's collector holds %+v", when, events)
			}
			for _, subscription := range subscriptions {
				select {
				case notice := <-subscription.C():
					t.Fatalf("%s, a subscriber got %+v", when, notice)
				default:
				}
			}
			if m.nextEventID != counter {
				t.Fatalf("%s, the event counter is %d, want %d", when, m.nextEventID, counter)
			}
		}
		steps := []planActAtomicStep{}
		failing := context.WithValue(collected, planActAtomicHookKey{}, planActAtomicHook(func(staged *memory, step planActAtomicStep, _ string) error {
			steps = append(steps, step)
			if staged.nextEventID == counter || len(*staged.staged) == 0 {
				t.Fatalf("at %s the act has staged no event or no notice", step)
			}
			quiet("inside the act at " + string(step))
			if step == planActAtomicPlanMoved {
				return ErrPlanActAtomicForTest
			}
			return nil
		}))
		if _, err := planActAtomicAttach(failing, st, "observed", "attach"); !errors.Is(err, ErrPlanActAtomicForTest) {
			t.Fatalf("the attach returned %v, want the injected error", err)
		}
		if !slices.Equal(steps, []planActAtomicStep{planActAtomicOrderCancelled, planActAtomicPlanMoved}) {
			t.Fatalf("the act ran the steps %v", steps)
		}
		quiet("after the failed act")

		held := len(m.events["observed"])
		if _, err := planActAtomicAttach(collected, st, "observed", "attach"); err != nil {
			t.Fatal(err)
		}
		var stored, reported []int64
		for _, event := range m.events["observed"][held:] {
			stored = append(stored, event.ID)
		}
		for _, event := range collector.Events() {
			reported = append(reported, event.ID)
		}
		if len(stored) == 0 || !slices.Equal(stored, reported) || !slices.IsSorted(reported) {
			t.Fatalf("the accepted act reported the events %v, want the stored %v in order", reported, stored)
		}
		for i, subscription := range subscriptions {
			select {
			case <-subscription.C():
			default:
				t.Fatalf("subscriber %d got no notice of the accepted act", i)
			}
		}
	})

	// The copy leaves most of the store empty, so an accepted act installs the
	// collections that it writes and no other.
	t.Run("install", func(t *testing.T) {
		written := []string{"events", "interventions", "jobs", "lineage", "nextEventID", "riskOrders", "setupChanges", "specs", "staleContext", "taskActivity", "tasks", "workOrders"}
		for name, act := range map[string]func(context.Context, Backend, string) error{
			"attach": func(ctx context.Context, st Backend, id string) error {
				_, err := planActAtomicAttach(ctx, st, id, "install")
				return err
			},
			"policy": func(ctx context.Context, st Backend, id string) error {
				_, err := planActAtomicSetNotRequired(ctx, st, id, "install")
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				st, m := open(t)
				planActAtomicStageTask(t, base, st, "installed", core.StageSpec)
				planActAtomicStageTask(t, base, st, "second", core.StageSpec)
				// Read before any act runs, so an act that empties a collection
				// cannot hide behind an earlier one that emptied it too.
				untouched := planActAtomicFields(m)
				// With this act the store holds a risk order, a replay record and a
				// second task that the act under test must keep.
				if _, err := planActAtomicAttach(base, st, "second", "second"); err != nil {
					t.Fatal(err)
				}
				second, before := m.planActAtomicRowsLocked("second"), planActAtomicFields(m)
				if err := act(base, st, "installed"); err != nil {
					t.Fatal(err)
				}
				var changed []string
				for field, value := range planActAtomicFields(m) {
					if value != before[field] || !slices.Contains(written, field) && value != untouched[field] {
						changed = append(changed, field)
					}
				}
				slices.Sort(changed)
				if !slices.Equal(changed, written) {
					t.Fatalf("the act installed %v, want %v", changed, written)
				}
				requirePlanActAtomicRows(t, "an accepted act on another task", second, m.planActAtomicRowsLocked("second"))
			})
		}
	})

	// An order that the act selected and the sweep cannot cancel fails the act.
	t.Run("unselected", func(t *testing.T) {
		st, m := open(t)
		orderID := planActAtomicStageTask(t, base, st, "swept", core.StageSpec)
		cancel := func() ([]string, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			staged, ctx := m.stagePlanActLocked(base)
			return staged.cancelPlanActOrdersLocked(ctx, "swept", []string{orderID}, PlanActAttachPlan, ActorFromContext(base), time.Now().UTC())
		}
		if cancelled, err := cancel(); err != nil || !slices.Equal(cancelled, []string{orderID}) {
			t.Fatalf("the open order: cancelled %v err=%v", cancelled, err)
		}
		order := m.workOrders[orderID]
		order.State = core.WorkOrderCompleted
		m.workOrders[orderID] = order
		if cancelled, err := cancel(); !errors.Is(err, ErrSetupChangeConflict) {
			t.Fatalf("the completed order: cancelled %v err=%v, want a conflict", cancelled, err)
		}
	})
}
