package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runOperatorRecoveryTargets holds every backend to one rule for each operator
// recovery act: the act changes only the task that it names, writes one audit
// event that names the operator, and changes nothing when it is sent again
// with the same request (component-work-orders step 8 and rule 8;
// component-task-lifecycle rules 4 and 9). Each row stops two tasks of one
// workspace in the same way and acts on the first.
func runOperatorRecoveryTargets(t *testing.T, factory Factory) {
	for _, row := range []struct {
		name string
		seed func(*testing.T, Fixture) e03TargetCase
	}{
		{"Timeout", seedE03TargetTimeout},
		{"Released", seedE03TargetReleased},
		{"Retry", seedE03TargetRetry},
		{"Interrupted", seedE03TargetInterrupted},
	} {
		t.Run(row.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			runE03TargetAct(t, x, row.seed(t, x), row.seed(t, x))
		})
	}
	t.Run("Standalone", func(t *testing.T) { runE03TargetStandalone(t, factory.fresh(t, nil)) })
}

// e03TargetOperator is the person who recovers. The fixtures run as the
// system, so an audit that names the caller of a fixture shows.
var e03TargetOperator = store.Actor{ID: "e03-target-operator", Role: core.ActorHuman}

// e03TargetCase is one stopped task and the act that recovers it. The act
// captures its inputs once, so a second call sends the same request.
type e03TargetCase struct {
	taskID string
	// orders and rounds are the seeded order IDs and review rounds that every
	// snapshot of the task must hold.
	orders []string
	rounds []int
	act    func(context.Context) (any, error)
	// stored requires the recovered state in the stored rows of the task.
	stored func(*testing.T)
	// audit is the act's one audit kind, and target the payload values that
	// name the request and the recovered item.
	audit  string
	target map[string]any
	// companions counts the events the act writes beside its audit.
	companions map[string]int
	// allow removes the row's one known storage difference between the first
	// answer and its replay. Every other field still compares exactly.
	allow func(first, replay map[string]string)
}

func runE03TargetAct(t *testing.T, x Fixture, a, b e03TargetCase) {
	ctx := store.WithActor(x.Context, e03TargetOperator)
	beforeA := snapE03Target(t, x, "A", a)
	beforeB := snapE03Target(t, x, "B", b)

	result, err := a.act(ctx)
	requireOK(t, err)
	first := freezeE03Target(result)
	a.stored(t)
	afterB := snapE03Target(t, x, "B", b)
	requireE03TargetSame(t, "B after the recovery of A", beforeB.fields, afterB.fields)
	afterA := snapE03Target(t, x, "A", a)
	requireE03TargetAudit(t, a, beforeA.events, afterA.events)

	replay, err := a.act(ctx)
	requireOK(t, err)
	repeated := freezeE03Target(replay)
	if a.allow != nil {
		a.allow(first, repeated)
	}
	requireE03TargetSame(t, "the replay answer", first, repeated)
	requireE03TargetSame(t, "A after the replay", afterA.fields, snapE03Target(t, x, "A", a).fields)
	requireE03TargetSame(t, "B after the replay", beforeB.fields, snapE03Target(t, x, "B", b).fields)

	// The same act on B does change B, and the same reads show it.
	_, err = b.act(ctx)
	requireOK(t, err)
	b.stored(t)
	changed := snapE03Target(t, x, "B", b)
	requireE03TargetAudit(t, b, beforeB.events, changed.events)
	if len(diffE03Target(beforeB.fields, changed.fields)) == 0 {
		t.Fatal("the recovery of B changed nothing that the snapshot reads")
	}
}

// requireE03TargetAudit counts the events an act added to its own task. The
// events of a task sort by time and a fixture's tick can carry a later time,
// so the added events are the ones with new IDs.
func requireE03TargetAudit(t *testing.T, c e03TargetCase, before, after []core.Event) {
	t.Helper()
	known := map[int64]bool{}
	for _, event := range before {
		known[event.ID] = true
	}
	kinds := map[string]int{}
	var audits []core.Event
	for _, event := range after {
		if known[event.ID] {
			continue
		}
		kinds[event.Kind]++
		if event.Kind == c.audit {
			audits = append(audits, event)
		}
	}
	if len(after) != len(before)+e03TargetKindTotal(kinds) {
		t.Fatalf("the act kept %d of %d earlier events", len(after)-e03TargetKindTotal(kinds), len(before))
	}
	if len(audits) != 1 {
		t.Fatalf("the act wrote %d %s events, want 1: %v", len(audits), c.audit, kinds)
	}
	audit := audits[0]
	if audit.ActorID != e03TargetOperator.ID || audit.ActorRole != e03TargetOperator.Role {
		t.Fatalf("%s actor = %s/%s, want %s/%s", c.audit, audit.ActorID, audit.ActorRole, e03TargetOperator.ID, e03TargetOperator.Role)
	}
	var payload map[string]any
	requireOK(t, json.Unmarshal(audit.Payload, &payload))
	for key, want := range c.target {
		if fmt.Sprint(payload[key]) != fmt.Sprint(want) {
			t.Fatalf("%s payload %s = %v, want %v", c.audit, key, payload[key], want)
		}
	}
	if payload["automatic"] == true {
		t.Fatalf("%s payload marks the operator's act as automatic", c.audit)
	}
	for kind, want := range c.companions {
		if kinds[kind] != want {
			t.Fatalf("the act wrote %d %s events, want %d: %v", kinds[kind], kind, want, kinds)
		}
	}
}

var (
	e03TargetOrderTime    = regexp.MustCompile(`^\.WorkOrders\[\d+\]\.(CreatedAt|UpdatedAt|QueueEnteredAt|QueueDeadline)$`)
	e03TargetRetainedHash = regexp.MustCompile(`^\.RetainedOrders\[\d+\]\.ClientTokenHash$`)
)

// allowE03TargetStoredTimes cuts four times of each retried order to the
// microsecond that the databases keep. PostgreSQL returns the first answer
// from process memory and the replay from the stored rows.
func allowE03TargetStoredTimes(first, replay map[string]string) {
	for _, fields := range []map[string]string{first, replay} {
		for path, value := range fields {
			if !e03TargetOrderTime.MatchString(path) {
				continue
			}
			if at, err := time.Parse(time.RFC3339Nano, value); err == nil {
				fields[path] = at.Truncate(time.Microsecond).Format(time.RFC3339Nano)
			}
		}
	}
}

// allowE03TargetOmittedHash accepts an empty token hash on a retained order of
// the replay. Both databases replay stored JSON, which leaves the hash out. A
// hash that is neither empty nor the first answer's still differs.
func allowE03TargetOmittedHash(first, replay map[string]string) {
	for path, value := range replay {
		if hash, ok := first[path]; ok && value == "" && e03TargetRetainedHash.MatchString(path) {
			replay[path] = hash
		}
	}
}

func e03TargetKindTotal(kinds map[string]int) int {
	total := 0
	for _, n := range kinds {
		total += n
	}
	return total
}

func seedE03TargetOrder(t *testing.T, x Fixture) core.WorkOrder {
	t.Helper()
	entered := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	return seedQueuedOrder(t, x, core.StageImplement, entered.Add(-time.Minute), entered)
}

func claimE03Target(t *testing.T, x Fixture, id string, lease time.Duration) core.WorkOrder {
	t.Helper()
	session := "e03-target-" + id
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, id, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: lease, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	return claimed
}

// e03TargetRecovery is the recover act on one stopped implementation order.
func e03TargetRecovery(x Fixture, stopped core.WorkOrder, audit string) e03TargetCase {
	request := core.NewTaskID()
	return e03TargetCase{
		taskID: stopped.TaskID, orders: []string{stopped.ID}, audit: audit,
		target: map[string]any{"request_id": request, "work_order_id": stopped.ID},
		act: func(ctx context.Context) (any, error) {
			return RecoverWorkOrder(ctx, x.Backend, stopped.ID, request, queueWindow)
		},
		stored: func(t *testing.T) {
			t.Helper()
			order := storedOrder(t, x, stopped)
			if order.State != core.WorkOrderQueued || order.RetrySuppressed || order.LastAttemptOutcome != "" || !order.QueueEnteredAt.After(stopped.QueueEnteredAt) {
				t.Fatalf("recovery stored %+v, want %s queued, claimable, and entered after %s", order, stopped.ID, stopped.QueueEnteredAt)
			}
			jobs, err := x.Backend.ListJobs(x.Context, stopped.TaskID)
			requireOK(t, err)
			if len(jobs) != 1 || jobs[0].ID != stopped.JobID || jobs[0].State != core.JobPending {
				t.Fatalf("recovery left the jobs %+v, want %s pending", jobs, stopped.JobID)
			}
		},
	}
}

func seedE03TargetTimeout(t *testing.T, x Fixture) e03TargetCase {
	t.Helper()
	order := seedE03TargetOrder(t, x)
	claimed := claimE03Target(t, x, order.ID, time.Hour)
	claimed.State = core.WorkOrderTimedOut
	requireOK(t, UpdateWorkOrder(x.Context, x.Backend, claimed, core.WorkOrderCmdTimeout))
	stopped := storedOrder(t, x, order)
	if stopped.State != core.WorkOrderTimedOut {
		t.Fatalf("timeout stored %+v, want the order timed out", stopped)
	}
	return e03TargetRecovery(x, stopped, "work_order.recovered")
}

func seedE03TargetReleased(t *testing.T, x Fixture) e03TargetCase {
	t.Helper()
	order := seedE03TargetOrder(t, x)
	claimed := claimE03Target(t, x, order.ID, time.Hour)
	_, err := ReleaseWorkerClaim(x.Context, x.Backend, order.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "fixture released", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	stopped := storedOrder(t, x, order)
	if stopped.State != core.WorkOrderQueued || !stopped.RetrySuppressed {
		t.Fatalf("release stored %+v, want the order queued and suppressed", stopped)
	}
	// The order was queued already, so the act resets it without a state
	// change and records a redispatch.
	return e03TargetRecovery(x, stopped, "work_order.redispatched")
}

// seedE03TargetRound seeds a two-seat round whose first seat has its verdict
// and stops the second seat.
func seedE03TargetRound(t *testing.T, x Fixture, stop func(seat core.WorkOrder), broken func(core.WorkOrder) bool) (core.Task, []core.WorkOrder) {
	t.Helper()
	task, orders := seedReviewRoundWithVerdict(t, x.Backend, x.Context, x.Workspace)
	stop(orders[1])
	done, seat := storedOrder(t, x, orders[0]), storedOrder(t, x, orders[1])
	if done.State != core.WorkOrderCompleted || !broken(seat) {
		t.Fatalf("round stored seats %+v and %+v, want one completed and one stopped", done, seat)
	}
	return task, []core.WorkOrder{done, seat}
}

func seedE03TargetRetry(t *testing.T, x Fixture) e03TargetCase {
	t.Helper()
	task, seats := seedE03TargetRound(t, x,
		func(seat core.WorkOrder) { timeOutReviewSeat(t, x.Backend, x.Context, seat.ID) },
		func(seat core.WorkOrder) bool { return seat.State == core.WorkOrderTimedOut })
	jobs, orders := reviewRound(task.ID, 2)
	request := store.ReviewRoundRetryRequest{TaskID: task.ID, RequestID: core.NewTaskID(), PriorRound: 1, Reason: "Try the round again.", PRHead: "fixture-head"}
	return e03TargetCase{
		taskID: task.ID, orders: orderIDs(seats), rounds: []int{1}, audit: "review.round_retried",
		target:     map[string]any{"request_id": request.RequestID, "task_id": task.ID, "prior_round": 1, "new_round": 2},
		companions: map[string]int{"job.created": 2, "work_order.created": 2, "review.round_created": 1},
		allow:      allowE03TargetStoredTimes,
		act: func(ctx context.Context) (any, error) {
			return RetryReviewRound(ctx, x.Backend, request, slices.Clone(jobs), slices.Clone(orders))
		},
		stored: func(t *testing.T) {
			t.Helper()
			for _, order := range orders {
				if stored := storedOrder(t, x, order); stored.State != core.WorkOrderQueued || stored.ReviewRound != 2 || stored.ReviewSeat != order.ReviewSeat {
					t.Fatalf("retry stored %+v, want seat %d of round 2 queued", stored, order.ReviewSeat)
				}
			}
			// These two checks report and go on, so that a record which the
			// other task lost shows as well.
			rounds, err := x.Backend.ListReviewRoundSeats(x.Context, task.ID)
			requireOK(t, err)
			if i := slices.IndexFunc(rounds, func(round store.ReviewRoundSeats) bool { return round.ReviewRound == 2 }); i < 0 || rounds[i].SeatCount != 2 {
				t.Errorf("retry left the round records %+v, want round 2 with two seats", rounds)
			}
			stored, err := x.Backend.ListJobs(x.Context, task.ID)
			requireOK(t, err)
			for _, order := range orders {
				jobID := storedOrder(t, x, order).JobID
				if i := slices.IndexFunc(stored, func(job core.Job) bool { return job.ID == jobID }); jobID != order.JobID || i < 0 || stored[i].State != core.JobPending || stored[i].Stage != core.StageReview {
					t.Errorf("round 2 order %s links job %q in the jobs %+v, want %s pending", order.ID, jobID, stored, order.JobID)
				}
			}
		},
	}
}

func seedE03TargetInterrupted(t *testing.T, x Fixture) e03TargetCase {
	t.Helper()
	task, seats := seedE03TargetRound(t, x,
		func(seat core.WorkOrder) {
			claimed := claimE03Target(t, x, seat.ID, time.Nanosecond)
			tickTask(t, x, seat.TaskID, claimed.LeaseExpiresAt.Add(time.Millisecond))
		},
		func(seat core.WorkOrder) bool {
			return seat.State == core.WorkOrderQueued && seat.RetrySuppressed && seat.LastAttemptOutcome == core.WorkOrderOutcomeExpired
		})
	request := store.InterruptedReviewRecoveryRequest{TaskID: task.ID, RequestID: core.NewTaskID(), Round: 1}
	return e03TargetCase{
		taskID: task.ID, orders: orderIDs(seats), rounds: []int{1}, audit: "review.round_recovered",
		target:     map[string]any{"request_id": request.RequestID, "review_round": 1, "recovered_seats": 1, "retained_completed_seats": 1},
		companions: map[string]int{"review.seat_recovered": 1, "review.seat_recovery_skipped": 1},
		allow:      allowE03TargetOmittedHash,
		act: func(ctx context.Context) (any, error) {
			return RecoverInterruptedReviewRound(ctx, x.Backend, request, queueWindow)
		},
		stored: func(t *testing.T) {
			t.Helper()
			seat := storedOrder(t, x, seats[1])
			if seat.State != core.WorkOrderQueued || seat.RetrySuppressed || seat.LastAttemptOutcome != "" || seat.ReviewRound != 1 || seat.RedispatchCount != seats[1].RedispatchCount+1 {
				t.Fatalf("recovery stored %+v, want seat 2 of round 1 requeued", seat)
			}
			requireE03TargetSame(t, "the seat with a verdict", freezeE03Target(seats[0]), freezeE03Target(storedOrder(t, x, seats[0])))
		},
	}
}

// runE03TargetStandalone proves that a redispatch sent on its own refuses an
// order that is stored stale, because such an order already reads as queued.
// The command takes no request ID, so its second call repeats the arguments.
func runE03TargetStandalone(t *testing.T, x Fixture) {
	ctx := store.WithActor(x.Context, e03TargetOperator)
	a, b := seedE03TargetOrder(t, x), seedE03TargetOrder(t, x)
	snap := func(label string, order core.WorkOrder) e03TargetSnapshot {
		t.Helper()
		return snapE03Target(t, x, label, e03TargetCase{taskID: order.TaskID, orders: []string{order.ID}})
	}
	for _, order := range []core.WorkOrder{a, b} {
		seedStoredStale(t, x, order, false, time.Time{})
		projected, err := x.Backend.GetWorkOrder(x.Context, order.ID)
		requireOK(t, err)
		if projected.State != core.WorkOrderQueued {
			t.Fatalf("stored stale order %s reads as %s, want queued", order.ID, projected.State)
		}
	}
	beforeA, beforeB := snap("A", a), snap("B", b)
	for call := 1; call <= 2; call++ {
		if _, err := RedispatchWorkOrder(ctx, x.Backend, a.ID, queueWindow); core.RefusalCodeOf(err) != core.OrderNotStaleCode {
			t.Fatalf("redispatch %d: err=%v, want the code %s", call, err, core.OrderNotStaleCode)
		}
		requireE03TargetSame(t, fmt.Sprintf("A after redispatch %d", call), beforeA.fields, snap("A", a).fields)
		requireE03TargetSame(t, fmt.Sprintf("B after redispatch %d", call), beforeB.fields, snap("B", b).fields)
	}
	// The order clock does return each order to the queue, and the same reads
	// show both the state and the event.
	for _, order := range []core.WorkOrder{a, b} {
		before := snap("the ticked task", order)
		if acted := tickTask(t, x, order.TaskID, time.Now().UTC()); acted != 1 {
			t.Fatalf("tick of %s acted %d times, want 1", order.TaskID, acted)
		}
		after := snap("the ticked task", order)
		if stored := storedOrder(t, x, order); stored.State != core.WorkOrderQueued {
			t.Fatalf("tick stored %s as %s, want queued", order.ID, stored.State)
		}
		if got := eventKinds(after.events); !slices.Equal(got, append(eventKinds(before.events), "work_order.redispatched")) || len(diffE03Target(before.fields, after.fields)) == 0 {
			t.Fatalf("tick of %s left the events %v, want one more work_order.redispatched", order.TaskID, got)
		}
	}
}

// e03TargetSnapshot is every stored record of one task. fields is a frozen
// copy that shares no memory with the backend.
type e03TargetSnapshot struct {
	fields map[string]string
	events []core.Event
}

func snapE03Target(t *testing.T, x Fixture, label string, c e03TargetCase) e03TargetSnapshot {
	t.Helper()
	taskID := c.taskID
	task, err := x.Backend.GetTask(x.Context, taskID)
	requireOK(t, err)
	orders, err := x.Backend.ListTaskWorkOrdersStored(x.Context, taskID)
	requireOK(t, err)
	rounds, err := x.Backend.ListReviewRoundSeats(x.Context, taskID)
	requireOK(t, err)
	jobs, err := x.Backend.ListJobs(x.Context, taskID)
	requireOK(t, err)
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	record := struct {
		Task   core.Task
		Orders map[string]core.WorkOrder
		Rounds map[int]store.ReviewRoundSeats
		Jobs   map[string]core.Job
		Events []core.Event
	}{task, map[string]core.WorkOrder{}, map[int]store.ReviewRoundSeats{}, map[string]core.Job{}, events}
	for _, order := range orders {
		// The stored read leaves these three fields out, and the projected read
		// has them. The projected read also shows a stored stale order as
		// queued, so every other field stays as stored.
		projected, err := x.Backend.GetWorkOrder(x.Context, order.ID)
		requireOK(t, err)
		order.ServedRequirementSnapshot = projected.ServedRequirementSnapshot
		order.GovernanceSnapshot = projected.GovernanceSnapshot
		order.GovernanceSnapshotDigest = projected.GovernanceSnapshotDigest
		record.Orders[order.ID] = order
	}
	for _, round := range rounds {
		record.Rounds[round.ReviewRound] = round
	}
	for _, job := range jobs {
		record.Jobs[job.ID] = job
	}
	if task.ID != taskID || len(events) == 0 {
		t.Fatalf("%s reads task %q with %d events, want %s and its events", label, task.ID, len(events), taskID)
	}
	for _, id := range c.orders {
		order, ok := record.Orders[id]
		if !ok {
			t.Fatalf("%s order %s is missing", label, id)
		}
		if _, ok := record.Jobs[order.JobID]; !ok {
			t.Fatalf("%s job %s is missing", label, order.JobID)
		}
	}
	for _, round := range c.rounds {
		if record.Rounds[round].SeatCount == 0 {
			t.Fatalf("%s review round %d is missing", label, round)
		}
	}
	return e03TargetSnapshot{fields: freezeE03Target(record), events: slices.Clone(events)}
}

// freezeE03Target copies every field of value, also the fields that JSON
// leaves out, into text keyed by path. A time becomes its instant, so a
// location or a monotonic reading makes no difference. A nil map or slice
// differs from an empty one.
func freezeE03Target(value any) map[string]string {
	fields := map[string]string{}
	var walk func(path string, v reflect.Value)
	walk = func(path string, v reflect.Value) {
		switch {
		case v.Kind() == reflect.Interface, v.Kind() == reflect.Pointer:
			if v.IsNil() {
				fields[path] = "nil"
				return
			}
			walk(path, v.Elem())
		case (v.Kind() == reflect.Map || v.Kind() == reflect.Slice) && v.IsNil():
			fields[path] = "nil"
		case v.Type() == reflect.TypeFor[time.Time]():
			fields[path] = v.Interface().(time.Time).UTC().Format(time.RFC3339Nano)
		case v.Kind() == reflect.Struct:
			for i := range v.NumField() {
				walk(path+"."+v.Type().Field(i).Name, v.Field(i))
			}
		case v.Kind() == reflect.Map:
			fields[path] = fmt.Sprintf("%d entries", v.Len())
			for _, key := range v.MapKeys() {
				walk(fmt.Sprintf("%s[%v]", path, key), v.MapIndex(key))
			}
		case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8:
			fields[path] = "bytes " + string(v.Bytes())
		case v.Kind() == reflect.Slice:
			fields[path] = fmt.Sprintf("%d entries", v.Len())
			for i := range v.Len() {
				walk(fmt.Sprintf("%s[%d]", path, i), v.Index(i))
			}
		default:
			fields[path] = fmt.Sprint(v)
		}
	}
	walk("", reflect.ValueOf(value))
	return fields
}

func diffE03Target(want, got map[string]string) []string {
	var out []string
	for path, value := range want {
		if other, ok := got[path]; !ok {
			out = append(out, fmt.Sprintf("%s: %q is missing", path, value))
		} else if other != value {
			out = append(out, fmt.Sprintf("%s: %q became %q", path, value, other))
		}
	}
	for path, value := range got {
		if _, ok := want[path]; !ok {
			out = append(out, fmt.Sprintf("%s: %q is new", path, value))
		}
	}
	slices.Sort(out)
	return out
}

func requireE03TargetSame(t *testing.T, what string, want, got map[string]string) {
	t.Helper()
	if diff := diffE03Target(want, got); len(diff) > 0 {
		t.Fatalf("%s changed:\n%s", what, strings.Join(diff[:min(len(diff), 20)], "\n"))
	}
}
