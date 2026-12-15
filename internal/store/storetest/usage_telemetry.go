package storetest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// usageFigures are the stored usage values of one order or job. Cost is nil
// when none is known (req-usage-telemetry AC-2.1).
type usageFigures struct {
	in, out, read, write int64
	cost                 *float64
}

func requireUsageFigures(t *testing.T, label string, got, want usageFigures) {
	t.Helper()
	if got.in != want.in || got.out != want.out || got.read != want.read || got.write != want.write || (got.cost == nil) != (want.cost == nil) || (got.cost != nil && *got.cost != *want.cost) {
		t.Fatalf("%s usage = %d/%d cache %d/%d cost %s, want %d/%d cache %d/%d cost %s", label,
			got.in, got.out, got.read, got.write, costText(got.cost), want.in, want.out, want.read, want.write, costText(want.cost))
	}
}

func costText(cost *float64) string {
	encoded, _ := json.Marshal(cost)
	return string(encoded)
}

func orderUsage(order core.WorkOrder) usageFigures {
	return usageFigures{order.TokensIn, order.TokensOut, order.CacheReadTokens, order.CacheWriteTokens, order.KnownCostUSD()}
}

func jobUsage(job core.Job) usageFigures {
	return usageFigures{job.TokensIn, job.TokensOut, job.CacheReadTokens, job.CacheWriteTokens, job.CostUSD}
}

// requireStoredUsage reads the order and its job back through every read that
// decodes the usage columns, so no read path drops one of them.
func requireStoredUsage(t *testing.T, x Fixture, label string, order core.WorkOrder, want usageFigures, resolved string) {
	t.Helper()
	st, ctx := x.Backend, x.Context
	stored, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	orders := map[string]core.WorkOrder{"GetWorkOrder": stored}
	if orders["GetWorkOrderWithoutSnapshots"], err = st.GetWorkOrderWithoutSnapshots(ctx, order.ID); err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string]func() ([]core.WorkOrder, error){
		"ListTaskWorkOrders":     func() ([]core.WorkOrder, error) { return st.ListTaskWorkOrders(ctx, order.TaskID) },
		"ListWorkOrders":         func() ([]core.WorkOrder, error) { return st.ListWorkOrders(ctx) },
		"ListWorkOrdersForTasks": func() ([]core.WorkOrder, error) { return st.ListWorkOrdersForTasks(ctx, []string{order.TaskID}) },
	} {
		listed, err := list()
		requireOK(t, err)
		for _, item := range listed {
			if item.ID == order.ID {
				orders[name] = item
			}
		}
		if orders[name].ID != order.ID {
			t.Fatalf("%s: %s lost the order", label, name)
		}
	}
	for name, read := range orders {
		requireUsageFigures(t, label+" "+name, orderUsage(read), want)
		if read.ResolvedModel != resolved || read.Model != stored.Model {
			t.Fatalf("%s %s: resolved model %q claim model %q, want %q and %q", label, name, read.ResolvedModel, read.Model, resolved, stored.Model)
		}
	}
	listed, err := st.ListJobs(ctx, order.TaskID)
	requireOK(t, err)
	page, err := st.ListJobPage(ctx, order.TaskID, store.PageQuery{Limit: 50})
	requireOK(t, err)
	jobs := map[string]core.Job{}
	for name, items := range map[string][]core.Job{"ListJobs": listed, "ListJobPage": page.Jobs} {
		for _, job := range items {
			if job.ID == order.JobID {
				jobs[name] = job
			}
		}
		if jobs[name].ID != order.JobID {
			t.Fatalf("%s: %s lost the job", label, name)
		}
	}
	if latest, found, err := st.GetLatestJob(ctx, order.TaskID); err != nil {
		t.Fatal(err)
	} else if found && latest.ID == order.JobID {
		jobs["GetLatestJob"] = latest
	}
	for name, job := range jobs {
		requireUsageFigures(t, label+" "+name, jobUsage(job), want)
	}
}

// writeUsage applies the metadata and job updates that report_usage performs.
func writeUsage(t *testing.T, x Fixture, orderID string, want usageFigures, resolved string) {
	t.Helper()
	st, ctx := x.Backend, x.Context
	order, err := st.GetWorkOrder(ctx, orderID)
	requireOK(t, err)
	order.TokensIn, order.TokensOut, order.CacheReadTokens, order.CacheWriteTokens = want.in, want.out, want.read, want.write
	order.UsageReported, order.SelfReported, order.ResolvedModel = true, true, resolved
	if want.cost != nil {
		order.CostUSD, order.CostReported = *want.cost, true
	}
	requireOK(t, UpdateWorkOrder(ctx, st, order, taskops.WorkOrderMetadataCommand))
	jobs, err := st.ListJobs(ctx, order.TaskID)
	requireOK(t, err)
	for _, job := range jobs {
		if job.ID == order.JobID {
			job.TokensIn, job.TokensOut, job.CacheReadTokens, job.CacheWriteTokens, job.CostUSD = want.in, want.out, want.read, want.write, want.cost
			requireOK(t, st.UpdateJob(ctx, job))
		}
	}
}

// runUsageTelemetryRoundTrip stores cache counts, a cost, and a resolved
// model, then replaces them, resetting counts to zero, and stores a cost of
// zero that stays apart from an unknown one (req-usage-telemetry AC-2.1,
// AC-2.4).
func runUsageTelemetryRoundTrip(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x)
	_, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{SessionID: order.ID + "-session", ClientToken: "fixture", Model: "claim-model", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	requireStoredUsage(t, x, "unreported", order, usageFigures{}, "")
	cost, zero := 1.25, 0.0
	for _, step := range []struct {
		name     string
		want     usageFigures
		resolved string
	}{
		{"counts with no cost", usageFigures{in: 40, out: 9, read: 5_000_000_000, write: 7}, ""},
		{"every figure", usageFigures{in: 80, out: 18, read: 5_000_000_001, write: 8, cost: &cost}, "resolved-model"},
		{"counts and cost reset to zero", usageFigures{cost: &zero}, "resolved-model-2"},
	} {
		writeUsage(t, x, order.ID, step.want, step.resolved)
		requireStoredUsage(t, x, step.name, order, step.want, step.resolved)
	}
	stored, err := x.Backend.GetWorkOrder(x.Context, order.ID)
	requireOK(t, err)
	if stored.Model != "claim-model" {
		t.Fatalf("claim model = %q", stored.Model)
	}
}

// runUsageTelemetryCreate stores the usage figures a created order and job
// carry, which each backend writes beside its baseline insert.
func runUsageTelemetryCreate(t *testing.T, x Fixture) {
	zero := 0.0
	want := usageFigures{in: 3, out: 2, read: 11, write: 12, cost: &zero}
	task := newAggregateTask(t, x)
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending, TokensIn: want.in, TokensOut: want.out, CacheReadTokens: want.read, CacheWriteTokens: want.write, CostUSD: want.cost}
	requireOK(t, x.Backend.CreateJob(x.Context, job))
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, State: core.WorkOrderQueued, CreatedAt: task.CreatedAt,
		TokensIn: want.in, TokensOut: want.out, CacheReadTokens: want.read, CacheWriteTokens: want.write, CostReported: true, ResolvedModel: "resolved-model"}
	requireOK(t, CreateWorkOrder(x.Context, x.Backend, order))
	requireStoredUsage(t, x, "created", order, want, "resolved-model")
}

// runUsageTelemetrySettlement settles a review seat whose order holds usage
// its job does not, so only the settlement can copy it. Each backend copies
// the cache counts and the known cost beside the tokens, and an order with no
// known cost gives its job none (req-usage-telemetry AC-2.1, AC-2.4).
func runUsageTelemetrySettlement(t *testing.T, x Fixture) {
	cost, zero := 2.5, 0.0
	for name, want := range map[string]usageFigures{
		"known cost":   {in: 60, out: 12, read: 900, write: 30, cost: &cost},
		"zero cost":    {in: 61, out: 13, read: 901, write: 31, cost: &zero},
		"unknown cost": {in: 62, out: 14, read: 902, write: 32},
	} {
		_, orders := ffRound(t, x, 1, false)
		seat := orders[0]
		session := ffClaim(t, x, seat)
		order := ffOrder(t, x, seat.ID)
		order.TokensIn, order.TokensOut, order.CacheReadTokens, order.CacheWriteTokens = want.in, want.out, want.read, want.write
		if want.cost != nil {
			order.CostUSD, order.CostReported = *want.cost, true
		}
		requireOK(t, UpdateWorkOrder(x.Context, x.Backend, order, taskops.WorkOrderMetadataCommand))
		requireOK(t, ffAccept(x, ffDecision(seat, "approve", session)))
		if settled := ffOrder(t, x, seat.ID); settled.State != core.WorkOrderCompleted {
			t.Fatalf("%s: settled order state = %s", name, settled.State)
		}
		requireStoredUsage(t, x, name, seat, want, "")
		events, err := x.Backend.ListEvents(x.Context, seat.TaskID)
		requireOK(t, err)
		found := false
		for _, event := range events {
			var job core.Job
			if event.Kind == "job.updated" && event.JobID == seat.JobID && json.Unmarshal(event.Payload, &job) == nil && job.State == core.JobDone {
				found = true
				requireUsageFigures(t, name+" job.updated", jobUsage(job), want)
			}
		}
		if !found {
			t.Fatalf("%s: the settlement recorded no job.updated event", name)
		}
	}
}

// runUsageTelemetryLateReport updates the usage of a submitted and a completed
// order. The figures change, and the state, the claim, the deadlines, and
// updated_at do not, because await_review and the choice of a review round's
// sealed context read updated_at (DEC-1; req-usage-telemetry REQ-1).
func runUsageTelemetryLateReport(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	implement := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, implement.ID, core.WorkOrderClaim{SessionID: implement.ID + "-session", ClientToken: "fixture", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	claimed.State = core.WorkOrderSubmitted
	requireOK(t, UpdateWorkOrder(ctx, st, claimed, core.WorkOrderCmdSubmitForReview))
	_, orders := ffRound(t, x, 1, false)
	ffVerdict(t, x, orders[0], "approve")
	for id, state := range map[string]core.WorkOrderState{implement.ID: core.WorkOrderSubmitted, orders[0].ID: core.WorkOrderCompleted} {
		before := ffOrder(t, x, id)
		if before.State != state {
			t.Fatalf("fixture order state = %s, want %s", before.State, state)
		}
		taskBefore, err := st.GetTask(ctx, before.TaskID)
		requireOK(t, err)
		time.Sleep(2 * time.Millisecond)
		want := usageFigures{in: 500, out: 70, read: 4000, write: 90}
		writeUsage(t, x, id, want, "late-model")
		requireStoredUsage(t, x, "late report "+string(state), before, want, "late-model")
		after := ffOrder(t, x, id)
		if after.State != before.State || !after.UpdatedAt.Equal(before.UpdatedAt) || after.SessionID != before.SessionID || after.ClaimantID != before.ClaimantID || after.AttemptID != before.AttemptID || after.Model != before.Model ||
			!after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || !after.ExecutionDeadline.Equal(before.ExecutionDeadline) || after.HeadSHA != before.HeadSHA {
			t.Fatalf("late report changed the %s order: before %+v after %+v", state, before, after)
		}
		taskAfter, err := st.GetTask(ctx, before.TaskID)
		requireOK(t, err)
		if taskAfter.State != taskBefore.State || taskAfter.NextStage != taskBefore.NextStage || taskAfter.GateKind != taskBefore.GateKind {
			t.Fatalf("late report moved the task: before %+v after %+v", taskBefore, taskAfter)
		}
	}
}

// runUsageTelemetryDistinctModels reports a different resolved model on a
// claimed seat. The frozen review.distinct_models policy still judges the
// seat by the model its claim named (req-review-gates-evidence AC-2.10;
// req-usage-telemetry AC-2.4).
func runUsageTelemetryDistinctModels(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: seatFixtureHead, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 2), DistinctModels: true}, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}}
	requireOK(t, st.CreateTask(ctx, task))
	resolution := resolveSeats(t, x, task.ID, 1)
	jobs, orders := seatMembers(task.ID, 1, resolution.SeatCount)
	requireOK(t, createSeatRound(x, task.ID, resolution, jobs, orders))
	claim := func(order core.WorkOrder, model string) error {
		session := order.ID + "-" + core.NewTaskID()
		_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: ffWorker, SessionID: session, ClientToken: session + "-token", Model: model, Lease: time.Hour, ExecutionTimeout: time.Hour})
		return err
	}
	requireOK(t, claim(orders[0], "claim-model"))
	writeUsage(t, x, orders[0].ID, usageFigures{in: 1, out: 1}, "other-model")
	if err := claim(orders[1], "claim-model"); !errors.Is(err, store.ErrReviewSeatModelNotDistinct) || !strings.Contains(err.Error(), "claim-model") {
		t.Fatalf("a seat on the first seat's claim model err = %v", err)
	}
	requireOK(t, claim(orders[1], "other-model"))
	if held := ffOrder(t, x, orders[0].ID); held.Model != "claim-model" || held.ResolvedModel != "other-model" {
		t.Fatalf("first seat model %q resolved %q", held.Model, held.ResolvedModel)
	}
}
