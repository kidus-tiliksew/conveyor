package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// PlanActAtomicStep names the step of a plan act at which a fault fails it.
type PlanActAtomicStep string

const (
	// PlanActAtomicCancel fails the act after it cancelled its first order.
	PlanActAtomicCancel PlanActAtomicStep = "cancel"
	// PlanActAtomicLifecycle fails the act inside its lifecycle command, after
	// every cancellation and the plan-state move.
	PlanActAtomicLifecycle PlanActAtomicStep = "lifecycle"
)

// PlanActAtomicFaultRequest names the one act that a fault fails. Selected
// holds the orders that the act cancels, in ID order, and To is the plan state
// it moves the task to.
type PlanActAtomicFaultRequest struct {
	TaskID   string
	Step     PlanActAtomicStep
	Selected []string
	To       core.PlanState
}

// PlanActAtomicFault is one armed fault. The act runs on Backend under Context
// and returns Err. RequireRan fails the test unless the fault ran once and
// read, inside the act, the rows that the act had changed by then. Remove
// disarms the fault, so the same request can succeed.
type PlanActAtomicFault struct {
	Backend    store.Backend
	Context    context.Context
	Err        error
	RequireRan func(t *testing.T)
	Remove     func(t *testing.T)
}

// PlanActAtomicRow is one stored record with every column or field, hidden
// ones included.
type PlanActAtomicRow struct{ Table, Key, Record string }

// PlanActAtomicReplay is a replay record as an earlier release stored it.
// Exactly one of Policy and Attach is set, with the matching result.
type PlanActAtomicReplay struct {
	Policy       *store.SetupChangeRequest
	PolicyResult store.SetupChangeResult
	Attach       *store.AttachPlanRequest
	AttachResult store.AttachPlanResult
}

const (
	planActAtomicPlan   = "## What changes\nThe act is atomic.\n\n## Approach\nAttach a plan."
	planActAtomicReason = "the design changed"
	planActAtomicPadded = " \t" + planActAtomicReason + " \n"
)

var planActAtomicBlanks = map[string]string{"empty": "", "spaces": " \t\n "}

type planActAtomicSuite struct {
	x      Fixture
	st     store.Backend
	ctx    context.Context
	person store.Actor
}

// planActAtomicTask is a seeded task with the act that a case runs on it.
type planActAtomicTask struct {
	id string
	// selected are the orders that the act cancels, in ID order.
	selected []string
	attach   bool
	to       core.PlanState
	// state, next, and kinds are what an accepted act leaves: where the task
	// stands and the kinds of the events it records, sorted.
	state core.TaskState
	next  core.Stage
	kinds []string
}

// RunPlanStateActConformance proves on every backend that a plan-state change
// and a plan attach refuse a blank reason at the store, that a retry of an
// accepted act returns its first result, and that an act that is refused, or
// that fails while it cancels orders or inside its lifecycle command, leaves
// the task, its plan versions, orders, events, jobs, risk records and replay
// records byte for byte as they were.
func RunPlanStateActConformance(t *testing.T, x Fixture) {
	if x.PlanActAtomicFault == nil || x.PlanActAtomicRows == nil || x.SeedPlanActAtomicReplay == nil {
		t.Fatal("conformance fixture must provide PlanActAtomicFault, PlanActAtomicRows and SeedPlanActAtomicReplay")
	}
	credential := core.AuthenticatedCredential{ID: "pat_plan_state_acts", OwnerUserID: "usr_plan_state_acts", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	person := store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser}
	s := planActAtomicSuite{x: x, st: x.Backend, person: person, ctx: store.WithActor(store.WithCredential(x.Context, credential), person)}
	t.Run("reason-policy", func(t *testing.T) { s.reason(t, "I") })
	t.Run("reason-attach", func(t *testing.T) { s.reason(t, "A") })
	t.Run("legacy", func(t *testing.T) {
		t.Run("policy", func(t *testing.T) { s.legacy(t, "I") })
		t.Run("attach", func(t *testing.T) { s.legacy(t, "A") })
	})
	t.Run("refusal", func(t *testing.T) {
		for _, kind := range []string{"S", "I", "A"} {
			t.Run(kind, func(t *testing.T) { s.refusal(t, kind) })
		}
	})
	for _, kind := range []string{"S", "I", "A"} {
		t.Run(kind, func(t *testing.T) {
			for _, step := range []PlanActAtomicStep{PlanActAtomicCancel, PlanActAtomicLifecycle} {
				t.Run(string(step), func(t *testing.T) { s.failure(t, kind, step) })
			}
		})
	}
	t.Run("selected", s.selectedStates)
}

// createTask files a task under an enforcing risk policy with two earlier plan
// versions and an event of its own, so a lost collection shows as a lost row.
func (s planActAtomicSuite) createTask(t *testing.T, state core.TaskState, next core.Stage, plan core.PlanState) string {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: s.x.Workspace, Source: "api", Repo: s.x.Config.Repos[0].Name, Title: id, Body: "Plan act " + id, BaseBranch: "main",
		Branch: "conveyor/task-" + id, State: state, NextStage: next, PlanState: plan, PolicyVersion: 1,
		CreatedAt:     time.Now().UTC().Truncate(time.Microsecond),
		SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}}
	requireOK(t, s.st.CreateTask(s.x.Context, task))
	for _, content := range []string{"first plan", "second plan"} {
		_, err := s.st.CreateSpecVersion(s.x.Context, core.SpecVersion{TaskID: id, Content: content, Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{}),
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond)})
		requireOK(t, err)
	}
	requireOK(t, s.st.AppendEvent(s.x.Context, core.Event{TaskID: id, Kind: "task.note", Payload: core.JSONPayload(map[string]any{"note": "kept"})}))
	return id
}

func (s planActAtomicSuite) createOrder(t *testing.T, taskID string, stage core.Stage) string {
	t.Helper()
	id, now := taskID+"-"+string(stage)+"-1", time.Now().UTC().Truncate(time.Microsecond)
	requireOK(t, s.st.CreateJob(s.x.Context, core.Job{ID: id, TaskID: taskID, Stage: stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(s.x.Context, s.st, core.WorkOrder{ID: id, TaskID: taskID, JobID: id, Stage: stage, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
	return id
}

func (s planActAtomicSuite) claim(t *testing.T, orderID string) core.WorkOrder {
	t.Helper()
	order, err := ClaimWorkOrder(s.x.Context, s.st, orderID, core.WorkOrderClaim{ClaimantID: "run:plan-act", SessionID: "session-" + orderID, ClientToken: "token-" + orderID,
		Agent: "claude-code", Model: "plan-act-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	return order
}

// seed files one of the three acts, which cancel different orders:
//
//   - S: planning is next with a claimed plan order, and the act sets no plan
//     required.
//   - I: implementation is next with a queued implementation order, and the act
//     sets planning needed.
//   - A: both of those orders are open, and the act attaches a plan.
func (s planActAtomicSuite) seed(t *testing.T, kind string) planActAtomicTask {
	t.Helper()
	reroute := []string{"pipeline.transition_decided", "task.plan_state_changed", "task.setup.changed", "task.state_changed", "work_order.cancelled"}
	switch kind {
	case "S":
		id := s.createTask(t, core.TaskQueued, core.StageSpec, core.PlanNeeded)
		order := s.createOrder(t, id, core.StageSpec)
		s.claim(t, order)
		return planActAtomicTask{id: id, selected: []string{order}, to: core.PlanNotRequired, state: core.TaskQueued, next: core.StageImplement, kinds: reroute}
	case "I":
		id := s.createTask(t, core.TaskQueued, core.StageImplement, core.PlanNotRequired)
		return planActAtomicTask{id: id, selected: []string{s.createOrder(t, id, core.StageImplement)}, to: core.PlanNeeded, state: core.TaskQueued, next: core.StageSpec, kinds: reroute}
	case "A":
		id := s.createTask(t, core.TaskQueued, core.StageSpec, core.PlanNeeded)
		implement, spec := s.createOrder(t, id, core.StageImplement), s.createOrder(t, id, core.StageSpec)
		s.claim(t, spec)
		return planActAtomicTask{id: id, selected: []string{implement, spec}, attach: true, to: core.PlanAwaitingApproval, state: core.TaskAwaiting,
			kinds: []string{"job.created", "pipeline.transition_decided", "spec.version_created", "task.plan_state_changed", "task.state_changed",
				"work_order.cancelled", "work_order.cancelled", "work_order.created"}}
	}
	t.Fatalf("unknown act %s", kind)
	return planActAtomicTask{}
}

func (task planActAtomicTask) policyRequest(requestID, reason string) store.SetupChangeRequest {
	to := task.to
	return store.SetupChangeRequest{TaskID: task.id, RequestID: requestID, Reason: reason, Policy: &store.TaskPolicyChange{PlanState: &to}}
}

func (task planActAtomicTask) attachRequest(requestID, reason string) store.AttachPlanRequest {
	return store.AttachPlanRequest{Pause: true, TaskID: task.id, RequestID: requestID, Reason: reason, Plan: planActAtomicPlan}
}

// act runs the task's act on st and returns the whole result as JSON with the
// orders that it reports as cancelled.
func (s planActAtomicSuite) act(ctx context.Context, st store.Backend, task planActAtomicTask, requestID, reason string) (string, []string, error) {
	if task.attach {
		result, err := taskops.ExecuteSetupChange(ctx, st, task.id, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, task.attachRequest(requestID, reason))
		})
		return string(core.JSONPayload(result)), result.CancelledWorkOrders, err
	}
	result, err := taskops.ExecuteSetupChange(ctx, st, task.id, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
		return st.ChangeTaskPolicyCommand(ctx, lease, task.policyRequest(requestID, reason))
	})
	return string(core.JSONPayload(result)), result.CancelledWorkOrders, err
}

// planActAtomicSnapshot is every stored record of the acted task, of a second
// task, and of the workspace itself.
type planActAtomicSnapshot struct {
	task, other, workspace []PlanActAtomicRow
}

func (s planActAtomicSuite) snapshot(t *testing.T, taskID, otherID string) planActAtomicSnapshot {
	t.Helper()
	snapshot := planActAtomicSnapshot{task: s.x.PlanActAtomicRows(t, s.ctx, taskID), other: s.x.PlanActAtomicRows(t, s.ctx, otherID), workspace: s.x.PlanActAtomicRows(t, s.ctx, "")}
	// Each compared table must hold a row before the act, or an equal pair of
	// empty reads would prove nothing.
	for _, table := range []string{"tasks", "task_specs", "work_orders", "events", "jobs"} {
		if len(planActAtomicTable(snapshot.task, table)) == 0 || len(planActAtomicTable(snapshot.other, table)) == 0 {
			t.Fatalf("the snapshot reads no %s row of task %s or %s", table, taskID, otherID)
		}
	}
	return snapshot
}

func planActAtomicTable(rows []PlanActAtomicRow, table string) []PlanActAtomicRow {
	var out []PlanActAtomicRow
	for _, row := range rows {
		if row.Table == table {
			out = append(out, row)
		}
	}
	return out
}

// requirePlanActAtomicSame compares two reads record by record and names the
// first table that differs, in the order the fixture reads them.
func requirePlanActAtomicSame(t *testing.T, what string, before, after []PlanActAtomicRow) {
	t.Helper()
	var tables []string
	for _, row := range slices.Concat(before, after) {
		if !slices.Contains(tables, row.Table) {
			tables = append(tables, row.Table)
		}
	}
	for _, table := range tables {
		was, is := planActAtomicTable(before, table), planActAtomicTable(after, table)
		for i := range min(len(was), len(is)) {
			if was[i] != is[i] {
				t.Fatalf("%s changed %s row %s:\nbefore %s\nafter  %s", what, table, is[i].Key, was[i].Record, is[i].Record)
			}
		}
		if len(was) != len(is) {
			t.Fatalf("%s left %d %s rows, want %d: %+v", what, len(is), table, len(was), is[min(len(was), len(is)):])
		}
	}
}

func requirePlanActAtomicUnchanged(t *testing.T, what string, before, after planActAtomicSnapshot) {
	t.Helper()
	requirePlanActAtomicSame(t, what, before.task, after.task)
	requirePlanActAtomicSame(t, what+" (second task)", before.other, after.other)
	requirePlanActAtomicSame(t, what+" (workspace)", before.workspace, after.workspace)
}

func (s planActAtomicSuite) events(t *testing.T, taskID string) []core.Event {
	t.Helper()
	events, err := s.st.ListEvents(s.ctx, taskID)
	requireOK(t, err)
	return events
}

// newEvents returns the events of after that before does not hold.
func planActAtomicNewEvents(before, after []core.Event) []core.Event {
	var out []core.Event
	for _, event := range after {
		if !slices.ContainsFunc(before, func(held core.Event) bool { return held.ID == event.ID }) {
			out = append(out, event)
		}
	}
	return out
}

// requireAccepted runs the act and checks everything that a complete act
// stores: the cancelled orders, the task move, the kept and added plan
// versions, and the events. It returns the serialized result.
func (s planActAtomicSuite) requireAccepted(t *testing.T, ctx context.Context, task planActAtomicTask, requestID, reason string) string {
	t.Helper()
	before := s.events(t, task.id)
	result, cancelled, err := s.act(ctx, s.st, task, requestID, reason)
	if err != nil {
		t.Fatalf("the act was refused: %v", err)
	}
	if !slices.Equal(cancelled, task.selected) {
		t.Fatalf("the act cancelled %v, want %v", cancelled, task.selected)
	}
	for _, id := range task.selected {
		order, err := s.st.GetWorkOrder(s.ctx, id)
		requireOK(t, err)
		if order.State != core.WorkOrderCancelled || !order.RetrySuppressed || order.RetrySuppressionReason != store.PlanStateChangedSuppressionReason || order.SessionID != "" {
			t.Fatalf("order %s = %s suppressed=%t for %q session %q, want cancelled", id, order.State, order.RetrySuppressed, order.RetrySuppressionReason, order.SessionID)
		}
	}
	stored, err := s.st.GetTask(s.ctx, task.id)
	requireOK(t, err)
	if stored.PlanState != task.to || stored.State != task.state || stored.NextStage != task.next {
		t.Fatalf("task = %s/%s plan %s, want %s/%s plan %s", stored.State, stored.NextStage, stored.PlanState, task.state, task.next, task.to)
	}
	wantVersion := 2
	if task.attach {
		wantVersion = 3
	}
	latest, ok, err := s.st.GetLatestSpecVersion(s.ctx, task.id)
	if err != nil || !ok || latest.Version != wantVersion {
		t.Fatalf("latest plan version = %d ok=%t err=%v, want %d", latest.Version, ok, err, wantVersion)
	}
	for version, content := range map[int]string{1: "first plan", 2: "second plan"} {
		if spec, ok, err := s.st.GetSpecVersion(s.ctx, task.id, version); err != nil || !ok || spec.Content != content {
			t.Fatalf("plan version %d = %q ok=%t err=%v, want %q", version, spec.Content, ok, err, content)
		}
	}
	var kinds []string
	for _, event := range planActAtomicNewEvents(before, s.events(t, task.id)) {
		kinds = append(kinds, event.Kind)
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, task.kinds) {
		t.Fatalf("the act recorded %v, want %v", kinds, task.kinds)
	}
	return result
}

func requirePlanActAtomicBlankRefused(t *testing.T, name string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("a blank reason (%s) was accepted", name)
	}
	if !errors.Is(err, store.ErrRefusal) || errors.Is(err, store.ErrSetupChangeConflict) || err.Error() != "nonblank reason is required" {
		t.Fatalf("a blank reason (%s) answered %v, want the reason refusal", name, err)
	}
}

// reason refuses a blank reason on a fresh and on a used request ID, stores
// the trimmed reason, and replays a retry.
func (s planActAtomicSuite) reason(t *testing.T, kind string) {
	task, other := s.seed(t, kind), s.seed(t, "A")
	before := s.snapshot(t, task.id, other.id)
	for name, blank := range planActAtomicBlanks {
		_, _, err := s.act(s.ctx, s.st, task, core.NewTaskID(), blank)
		requirePlanActAtomicBlankRefused(t, name, err)
		requirePlanActAtomicUnchanged(t, "a blank reason", before, s.snapshot(t, task.id, other.id))
	}

	requestID := core.NewTaskID()
	first := s.requireAccepted(t, s.ctx, task, requestID, planActAtomicPadded)
	kindOfReason := "task.setup.changed"
	if task.attach {
		kindOfReason = "spec.version_created"
	}
	var recorded []string
	for _, event := range s.events(t, task.id) {
		var payload struct {
			Reason    string `json:"reason"`
			RequestID string `json:"request_id"`
		}
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if event.Kind == kindOfReason && payload.RequestID == requestID {
			recorded = append(recorded, payload.Reason)
		}
	}
	if !slices.Equal(recorded, []string{planActAtomicReason}) {
		t.Fatalf("the audit events hold the reasons %q, want one %q", recorded, planActAtomicReason)
	}
	accepted := s.snapshot(t, task.id, other.id)
	replays := planActAtomicTable(accepted.task, "task_setup_changes")
	if len(replays) != 1 || !strings.Contains(replays[0].Record, `"`+planActAtomicReason+`"`) {
		t.Fatalf("the replay records are %+v, want one with the trimmed reason %q", replays, planActAtomicReason)
	}
	requirePlanActAtomicSame(t, "an accepted act (second task)", before.other, accepted.other)

	for _, retry := range []string{planActAtomicReason, planActAtomicPadded} {
		again, _, err := s.act(s.ctx, s.st, task, requestID, retry)
		if err != nil || again != first {
			t.Fatalf("a retry with reason %q returned err=%v\n%s\nwant the first result\n%s", retry, err, again, first)
		}
		requirePlanActAtomicUnchanged(t, "a retry", accepted, s.snapshot(t, task.id, other.id))
	}
	for name, blank := range planActAtomicBlanks {
		_, _, err := s.act(s.ctx, s.st, task, requestID, blank)
		requirePlanActAtomicBlankRefused(t, name+" on a used request ID", err)
		requirePlanActAtomicUnchanged(t, "a blank reason on a used request ID", accepted, s.snapshot(t, task.id, other.id))
	}
}

// legacy covers a replay record that an earlier release stored with a blank
// reason: the blank retry is refused, a retry with a reason conflicts, and
// neither rewrites the record.
func (s planActAtomicSuite) legacy(t *testing.T, kind string) {
	task, other := s.seed(t, kind), s.seed(t, "A")
	stored, err := s.st.GetTask(s.ctx, task.id)
	requireOK(t, err)
	requestID, replay := core.NewTaskID(), PlanActAtomicReplay{}
	if task.attach {
		request := task.attachRequest(requestID, "")
		request.Actor = s.person
		replay.Attach, replay.AttachResult = &request, store.AttachPlanResult{RequestID: requestID, Task: stored, PlanVersion: 2, CancelledWorkOrders: []string{}}
	} else {
		request := task.policyRequest(requestID, "")
		request.PolicyActor = s.person
		replay.Policy, replay.PolicyResult = &request, store.SetupChangeResult{RequestID: requestID, Task: stored}
	}
	s.x.SeedPlanActAtomicReplay(t, s.ctx, replay)
	before := s.snapshot(t, task.id, other.id)
	if replays := planActAtomicTable(before.task, "task_setup_changes"); len(replays) != 1 {
		t.Fatalf("the seed stored %d replay records, want 1", len(replays))
	}
	for name, blank := range planActAtomicBlanks {
		_, _, err := s.act(s.ctx, s.st, task, requestID, blank)
		requirePlanActAtomicBlankRefused(t, name+" on a legacy request ID", err)
		requirePlanActAtomicUnchanged(t, "a blank retry of a legacy request", before, s.snapshot(t, task.id, other.id))
	}
	if _, _, err := s.act(s.ctx, s.st, task, requestID, planActAtomicReason); !errors.Is(err, store.ErrSetupChangeConflict) || !strings.Contains(err.Error(), "already used for different inputs") {
		t.Fatalf("a legacy request ID with a new reason answered %v, want the request ID conflict", err)
	}
	requirePlanActAtomicUnchanged(t, "a legacy request with a new reason", before, s.snapshot(t, task.id, other.id))
	// The same task takes the act under a request ID of its own.
	s.requireAccepted(t, s.ctx, task, core.NewTaskID(), planActAtomicReason)
}

// refusal runs each act on a task whose implementation order is claimed, and
// then on a task that differs only in that claim.
func (s planActAtomicSuite) refusal(t *testing.T, kind string) {
	seed := func(claimed bool) planActAtomicTask {
		task := planActAtomicTask{to: core.PlanNeeded, state: core.TaskQueued, next: core.StageSpec, kinds: []string{"pipeline.transition_decided", "task.plan_state_changed", "task.setup.changed", "task.state_changed", "work_order.cancelled"}}
		plan := core.PlanNotRequired
		switch kind {
		case "S":
			// The move to no plan required leaves an implementation order open.
			task.to, plan, task.next, task.kinds = core.PlanNotRequired, core.PlanNeeded, core.StageImplement, []string{"task.plan_state_changed", "task.setup.changed"}
		case "A":
			task.attach, task.to, task.state, task.next = true, core.PlanAwaitingApproval, core.TaskAwaiting, ""
			task.kinds = []string{"job.created", "pipeline.transition_decided", "spec.version_created", "task.plan_state_changed", "task.state_changed", "work_order.cancelled", "work_order.created"}
		}
		task.id = s.createTask(t, core.TaskQueued, core.StageImplement, plan)
		order := s.createOrder(t, task.id, core.StageImplement)
		if kind != "S" {
			task.selected = []string{order}
		}
		if claimed {
			s.claim(t, order)
		}
		return task
	}
	task, control, other := seed(true), seed(false), s.seed(t, "A")
	before := s.snapshot(t, task.id, other.id)
	_, _, err := s.act(s.ctx, s.st, task, core.NewTaskID(), planActAtomicReason)
	if !errors.Is(err, store.ErrSetupChangeConflict) || (!strings.Contains(err.Error(), "claimed implement order") && !strings.Contains(err.Error(), "has been claimed")) {
		t.Fatalf("the act on a claimed implementation answered %v, want the claim refusal", err)
	}
	requirePlanActAtomicUnchanged(t, "a refused act", before, s.snapshot(t, task.id, other.id))
	s.requireAccepted(t, s.ctx, control, core.NewTaskID(), planActAtomicReason)
	requirePlanActAtomicUnchanged(t, "an act on another task", planActAtomicSnapshot{task: before.task, other: before.other},
		planActAtomicSnapshot{task: s.x.PlanActAtomicRows(t, s.ctx, task.id), other: s.x.PlanActAtomicRows(t, s.ctx, other.id)})
}

// failure fails one act at one step, compares every stored record with the
// records read before it, and then runs the same request without the fault.
func (s planActAtomicSuite) failure(t *testing.T, kind string, step PlanActAtomicStep) {
	what := kind + "/" + string(step)
	task, other := s.seed(t, kind), s.seed(t, "A")
	before := s.snapshot(t, task.id, other.id)
	eventsBefore := s.events(t, task.id)
	fault := s.x.PlanActAtomicFault(t, s.ctx, PlanActAtomicFaultRequest{TaskID: task.id, Step: step, Selected: task.selected, To: task.to})
	notices := s.st.Changes().SubscribeTask(s.x.Workspace, task.id)
	defer notices.Close()

	requestID := core.NewTaskID()
	failedCtx, failedEvents := store.WithOccurrenceCollector(fault.Context)
	if _, _, err := s.act(failedCtx, fault.Backend, task, requestID, planActAtomicReason); !errors.Is(err, fault.Err) {
		t.Fatalf("%s returned %v, want the injected error %v", what, err, fault.Err)
	}
	fault.RequireRan(t)
	requirePlanActAtomicUnchanged(t, what, before, s.snapshot(t, task.id, other.id))
	select {
	case notice := <-notices.C():
		t.Fatalf("%s published %+v", what, notice)
	default:
	}
	// A durable backend reports an event before its transaction ends, and the
	// reader matches it by ID against the stored events. The in-memory store
	// reports only events that it kept.
	for _, event := range failedEvents.Events() {
		if !s.st.IsDurable() || slices.ContainsFunc(s.events(t, task.id), func(held core.Event) bool { return held.ID == event.ID }) {
			t.Fatalf("%s reported the event %+v to its caller", what, event)
		}
	}

	fault.Remove(t)
	keptCtx, keptEvents := store.WithOccurrenceCollector(s.ctx)
	first := s.requireAccepted(t, keptCtx, task, requestID, planActAtomicReason)
	after := s.snapshot(t, task.id, other.id)
	for _, table := range []string{"tasks", "work_orders", "events", "jobs", "task_setup_changes"} {
		if slices.Equal(planActAtomicTable(before.task, table), planActAtomicTable(after.task, table)) {
			t.Fatalf("%s: the accepted retry changed no %s row, so the comparison reads nothing", what, table)
		}
	}
	requirePlanActAtomicSame(t, what+" retry (second task)", before.other, after.other)
	wait, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	select {
	case notice := <-notices.C():
		if notice.Kind != changes.Task || notice.TaskID != task.id {
			t.Fatalf("%s: the accepted retry published %+v", what, notice)
		}
	case <-wait.Done():
		t.Fatalf("%s: the accepted retry published no notice", what)
	}
	var stored, reported []string
	for _, event := range planActAtomicNewEvents(eventsBefore, s.events(t, task.id)) {
		stored = append(stored, fmt.Sprintf("%d %s", event.ID, event.Kind))
	}
	for _, event := range keptEvents.Events() {
		reported = append(reported, fmt.Sprintf("%d %s", event.ID, event.Kind))
	}
	slices.Sort(stored)
	slices.Sort(reported)
	if len(stored) == 0 || !slices.Equal(stored, reported) {
		t.Fatalf("%s: the accepted retry reported the events %v, want the stored %v", what, reported, stored)
	}
	if again, _, err := s.act(s.ctx, s.st, task, requestID, planActAtomicReason); err != nil || again != first {
		t.Fatalf("%s: a second retry returned err=%v\n%s\nwant\n%s", what, err, again, first)
	}
	requirePlanActAtomicUnchanged(t, what+" second retry", after, s.snapshot(t, task.id, other.id))
}

// selectedStates accepts both acts for an open order in each state that they
// cancel, so the check that every selected order was cancelled refuses none.
func (s planActAtomicSuite) selectedStates(t *testing.T) {
	for _, state := range []core.WorkOrderState{core.WorkOrderQueued, core.WorkOrderStale, core.WorkOrderTimedOut, core.WorkOrderClaimed} {
		for _, kind := range []string{"policy", "attach"} {
			t.Run(string(state)+"/"+kind, func(t *testing.T) {
				id := s.createTask(t, core.TaskQueued, core.StageSpec, core.PlanNeeded)
				order := s.createOrder(t, id, core.StageSpec)
				switch state {
				case core.WorkOrderStale:
					s.x.SeedStoredStaleWorkOrder(t, s.x.Context, order, false, time.Time{})
				case core.WorkOrderTimedOut:
					claimed := s.claim(t, order)
					claimed.State = core.WorkOrderTimedOut
					requireOK(t, UpdateWorkOrder(s.x.Context, s.st, claimed, core.WorkOrderCmdTimeout))
				case core.WorkOrderClaimed:
					s.claim(t, order)
				}
				// The stored state, because a public read shows stale as queued.
				if seeded, err := s.st.ListTaskWorkOrdersStored(s.ctx, id); err != nil || len(seeded) != 1 || seeded[0].State != state {
					t.Fatalf("seeded orders = %+v err=%v, want one %s", seeded, err, state)
				}
				task := planActAtomicTask{id: id, attach: kind == "attach", to: core.PlanNotRequired}
				if task.attach {
					task.to = core.PlanAwaitingApproval
				}
				_, cancelled, err := s.act(s.ctx, s.st, task, core.NewTaskID(), planActAtomicReason)
				if err != nil || !slices.Equal(cancelled, []string{order}) {
					t.Fatalf("the act cancelled %v err=%v, want %s", cancelled, err, order)
				}
				if closed, err := s.st.GetWorkOrder(s.ctx, order); err != nil || closed.State != core.WorkOrderCancelled {
					t.Fatalf("order after the act = %s err=%v, want cancelled", closed.State, err)
				}
				stored, err := s.st.GetTask(s.ctx, id)
				if err != nil || stored.PlanState != task.to {
					t.Fatalf("plan state after the act = %s err=%v, want %s", stored.PlanState, err, task.to)
				}
			})
		}
	}
}
