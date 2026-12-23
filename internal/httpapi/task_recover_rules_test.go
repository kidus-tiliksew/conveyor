package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// These tests hold the task recovery rules that only the route kept: the
// first offered choice runs, redispatch runs when it is the offered choice,
// and a gate that waits for a person refuses recovery
// (feature-workflow-simplification rules 3 and 4; req-operator-next-action
// REQ-1, REQ-5).

const recover66414Plan = "## What changes\nNothing visible.\n\n## Approach\nTest it.\n\n## Files touched\n- a_test.go\n\n## Ordering\n1. Submit.\n\n## Risks\n- Drift.\n\n## Done criteria\n- The test passes."

// recover66414Store records each EnsureTaskEnqueued call that the server
// makes. The memory backends keep no queue row, so the call is the proof of a
// queue entry.
type recover66414Store struct {
	store.Store
	calls *[]string
}

func (s recover66414Store) EnsureTaskEnqueued(ctx context.Context, id string) error {
	err := s.Store.EnsureTaskEnqueued(ctx, id)
	call := "enqueue " + id
	if err != nil {
		call += ": " + err.Error()
	}
	*s.calls = append(*s.calls, call)
	return err
}

// recover66414Fixture is one server whose enqueue calls and dispatch wakes are
// recorded in order. st is the store below the recorder, so setup through it
// records nothing.
type recover66414Fixture struct {
	t      *testing.T
	server *Server
	st     store.Store
	ctx    context.Context
	calls  *[]string
}

func recover66414New(t *testing.T) *recover66414Fixture {
	t.Helper()
	server, st, ctx := newTaskRecoverTestServer(t)
	return recover66414Over(t, server, st, ctx)
}

func recover66414Over(t *testing.T, server *Server, st store.Store, ctx context.Context) *recover66414Fixture {
	t.Helper()
	calls := &[]string{}
	server.Store = recover66414Store{Store: st, calls: calls}
	server.OnCreate = func(_ context.Context, id string) { *calls = append(*calls, "wake "+id) }
	return &recover66414Fixture{t: t, server: server, st: st, ctx: ctx, calls: calls}
}

func (f *recover66414Fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// count returns how many recorded calls equal call.
func (f *recover66414Fixture) count(call string) int {
	n := 0
	for _, got := range *f.calls {
		if got == call {
			n++
		}
	}
	return n
}

func (f *recover66414Fixture) request(method, path string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path+"?workspace_id=demo", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(rec, req)
	return rec
}

// requireRecorders proves that both recorders see a task redispatch on this
// server, so an empty record above it means that none ran.
func (f *recover66414Fixture) requireRecorders(id string) {
	f.t.Helper()
	*f.calls = nil
	if rec := f.request(http.MethodPost, "/v1/tasks/"+id+"/redispatch"); rec.Code != http.StatusAccepted {
		f.t.Fatalf("control redispatch of %s: got %d want 202 body=%s", id, rec.Code, rec.Body)
	}
	if want := []string{"enqueue " + id, "wake " + id}; !slices.Equal(*f.calls, want) {
		f.t.Fatalf("control redispatch recorded %q, want %q", *f.calls, want)
	}
}

// action reads the statement of the task from the inputs that the recover
// route reads.
func (f *recover66414Fixture) action(id string) nextaction.NextAction {
	f.t.Helper()
	task, err := f.st.GetTask(f.ctx, id)
	f.must(err)
	opts := store.NextActionOptions{Now: time.Now().UTC(), Capabilities: map[core.Capability]bool{}}
	for _, capability := range nextActionCapabilities {
		opts.Capabilities[capability] = true
	}
	inputs, err := f.st.ReadActivityInputs(f.ctx, []string{id}, opts.Now)
	f.must(err)
	opts.MarkersLoaded, opts.Markers = true, inputs.Markers
	opts.OrdersLoaded, opts.Orders = true, inputs.Orders
	projected, err := store.ReadNextActions(f.ctx, f.st, []core.Task{task}, opts)
	f.must(err)
	action, ok := projected[id]
	if !ok {
		f.t.Fatalf("no next action for %s", id)
	}
	return action
}

// submitPlan sends a gated task through a claimed plan order, so it waits at
// plan approval with its plan version recorded. The dispatcher runs only when
// the test calls it.
func (f *recover66414Fixture) submitPlan(id string, mode riskpolicy.Mode) *dispatch.Dispatcher {
	f.t.Helper()
	contract := config.PolicyContract{}
	if mode != riskpolicy.ModeOff {
		contract.Risk = &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
	}
	f.must(f.st.CreateTask(f.ctx, core.Task{
		ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, PolicyVersion: 1, SpecApproval: true,
		State: core.TaskQueued, NextStage: core.StageSpec, CreatedAt: time.Now().UTC(), SetupContract: contract,
	}))
	cfg := &config.Config{
		Workspace: "demo", WorkOrderQueueTimeout: time.Hour, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec":      {Execution: config.ExecutionMCP, Timeout: time.Hour},
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour},
		}},
		Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor.git", Base: "main"}},
	}
	dispatcher := dispatch.New(f.st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	f.must(dispatcher.DispatchNow(f.ctx, id))
	orders, err := f.st.ListTaskWorkOrders(f.ctx, id)
	f.must(err)
	if len(orders) != 1 || orders[0].Stage != core.StageSpec || orders[0].State != core.WorkOrderQueued {
		f.t.Fatalf("orders after the plan dispatch = %+v, want one queued plan order", orders)
	}
	planner, err := storetest.ClaimWorkOrder(f.ctx, f.st, orders[0].ID, core.WorkOrderClaim{
		ClaimantID: "run:planner", SessionID: id + "-planner", ClientToken: id + "-planner-token", Agent: "codex", Model: "gpt", Lease: time.Hour, ExecutionTimeout: time.Hour,
	})
	f.must(err)
	service := &workorder.Service{Store: f.st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	_, err = service.SubmitPlan(f.ctx, planner.ID, planner.SessionID, pipeline.StructuredPlan{Markdown: recover66414Plan, Decomposition: []pipeline.DecompositionItem{}})
	f.must(err)
	return dispatcher
}

// approvalGap approves a record-mode plan and stops before the dispatch that
// follows. The task is queued for implementation with no implementation order,
// and its risk order is still open. It returns the risk order's ID.
func (f *recover66414Fixture) approvalGap(id string) string {
	f.t.Helper()
	dispatcher := f.submitPlan(id, riskpolicy.ModeRecord)
	current, err := f.st.GetTask(f.ctx, id)
	f.must(err)
	latest, _, err := f.st.GetLatestJob(f.ctx, id)
	f.must(err)
	approval := core.Intervention{TaskID: id, JobID: latest.ID, Action: core.InterventionApprove, ReasonCode: "plan-approved"}
	f.must(dispatcher.HandleIntervention(f.ctx, current, latest, approval))
	f.must(f.st.CreateIntervention(f.ctx, approval))
	f.requireQueuedForImplementation(id)
	risks, err := f.st.ListTaskRiskOrders(f.ctx, id)
	f.must(err)
	if len(risks) != 1 || risks[0].Order.State != core.WorkOrderQueued {
		f.t.Fatalf("risk orders after the approval = %+v, want one queued", risks)
	}
	return risks[0].Order.ID
}

func (f *recover66414Fixture) requireQueuedForImplementation(id string) {
	f.t.Helper()
	task, err := f.st.GetTask(f.ctx, id)
	f.must(err)
	if task.State != core.TaskQueued || task.NextStage != core.StageImplement {
		f.t.Fatalf("task %s is %s/%s, want queued/implement", id, task.State, task.NextStage)
	}
}

func (f *recover66414Fixture) order(id string) core.WorkOrder {
	f.t.Helper()
	order, err := f.st.GetWorkOrder(f.ctx, id)
	f.must(err)
	return order
}

// recover66414Choice returns the position of the offered choice with exactly
// this ID and route, or -1.
func recover66414Choice(action nextaction.NextAction, id, path string) int {
	return slices.IndexFunc(action.Choices, func(choice nextaction.Choice) bool {
		return choice.ID == id && choice.Method == http.MethodPost && choice.Path == path && choice.Allowed
	})
}

// recover66414Text writes every field of a value, with the fields that JSON
// leaves out and the values behind pointers. The text shares no memory with
// the store, so a later write cannot change an earlier reading.
func recover66414Text(value any) string {
	var b strings.Builder
	var write func(reflect.Value)
	write = func(v reflect.Value) {
		if v.IsValid() && v.CanInterface() {
			if at, ok := v.Interface().(time.Time); ok {
				b.WriteString(at.UTC().Format(time.RFC3339Nano))
				return
			}
		}
		switch v.Kind() {
		case reflect.Invalid:
			b.WriteString("nil")
		case reflect.Pointer, reflect.Interface:
			if v.IsNil() {
				b.WriteString("nil")
				return
			}
			write(v.Elem())
		case reflect.Struct:
			b.WriteString("{")
			for i := range v.NumField() {
				b.WriteString(v.Type().Field(i).Name + ":")
				write(v.Field(i))
				b.WriteString(" ")
			}
			b.WriteString("}")
		case reflect.Slice, reflect.Array:
			if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
				fmt.Fprintf(&b, "%q", v.Bytes())
				return
			}
			b.WriteString("[")
			for i := range v.Len() {
				write(v.Index(i))
				b.WriteString(" ")
			}
			b.WriteString("]")
		case reflect.Map:
			entries := make([]string, 0, v.Len())
			for _, key := range v.MapKeys() {
				entries = append(entries, recover66414Text(fmt.Sprint(key))+":"+recover66414Text(v.MapIndex(key).Interface()))
			}
			slices.Sort(entries)
			b.WriteString("map[" + strings.Join(entries, " ") + "]")
		default:
			fmt.Fprintf(&b, "%#v", v)
		}
	}
	write(reflect.ValueOf(value))
	return b.String()
}

// recover66414Records is one reading of everything a recovery could write.
type recover66414Records struct {
	task, orders, jobs, plan, interventions, eventLog string
	orderIDs                                          []string
	events, interventionCount                         int
}

const recover66414Marker = "fixture.recover66414_marker"

func (f *recover66414Fixture) records(id string) recover66414Records {
	f.t.Helper()
	var out recover66414Records
	task, err := f.st.GetTask(f.ctx, id)
	f.must(err)
	if task.ID != id {
		f.t.Fatalf("read task %q, want %q", task.ID, id)
	}
	out.task = recover66414Text(task)
	listed, err := f.st.ListTaskWorkOrders(f.ctx, id)
	f.must(err)
	for _, order := range listed {
		out.orderIDs = append(out.orderIDs, order.ID)
	}
	slices.Sort(out.orderIDs)
	for _, orderID := range out.orderIDs {
		order := f.order(orderID)
		if order.ID != orderID || order.TaskID != id {
			f.t.Fatalf("read order %q of task %q, want %q of %q", order.ID, order.TaskID, orderID, id)
		}
		out.orders += recover66414Text(order) + "\n"
	}
	jobs, err := f.st.ListJobs(f.ctx, id)
	f.must(err)
	out.jobs = recover66414Text(jobs)
	plan, ok, err := f.st.GetLatestSpecVersion(f.ctx, id)
	f.must(err)
	if ok {
		out.plan = recover66414Text(plan)
	}
	interventions, err := f.st.ListInterventions(f.ctx, id)
	f.must(err)
	out.interventions, out.interventionCount = recover66414Text(interventions), len(interventions)
	events, err := f.st.ListEvents(f.ctx, id)
	f.must(err)
	out.eventLog, out.events = recover66414Text(events), len(events)
	return out
}

// marked appends a setup event and returns the records with it, so the event
// reader is known to see what the fixture wrote.
func (f *recover66414Fixture) marked(id string) recover66414Records {
	f.t.Helper()
	f.must(f.st.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: recover66414Marker}))
	before := f.records(id)
	if len(before.orderIDs) == 0 || before.jobs == recover66414Text([]core.Job{}) || strings.Count(before.eventLog, recover66414Marker) != 1 {
		f.t.Fatalf("fixture %s is not populated: %+v", id, before)
	}
	return before
}

// requireSameTaskOrders compares the task and its orders.
func (f *recover66414Fixture) requireSameTaskOrders(name string, before, after recover66414Records) {
	f.t.Helper()
	if after.task != before.task {
		f.t.Fatalf("%s: task changed\nbefore %s\nafter  %s", name, before.task, after.task)
	}
	if !slices.Equal(after.orderIDs, before.orderIDs) || after.orders != before.orders {
		f.t.Fatalf("%s: order changed\nbefore %s\nafter  %s", name, before.orders, after.orders)
	}
}

// requireSameEvents compares the number of events and then what they hold.
func (f *recover66414Fixture) requireSameEvents(name string, before, after recover66414Records) {
	f.t.Helper()
	if after.events != before.events {
		f.t.Fatalf("%s: event count changed from %d to %d\nafter %s", name, before.events, after.events, after.eventLog)
	}
	if after.eventLog != before.eventLog {
		f.t.Fatalf("%s: events changed\nbefore %s\nafter  %s", name, before.eventLog, after.eventLog)
	}
}

// requireReaders writes one change of each kind and requires that the readers
// report it, so an equal reading means that nothing was written.
func (f *recover66414Fixture) requireReaders(id string) {
	f.t.Helper()
	before := f.records(id)
	f.must(f.st.UpdateTaskClassification(f.ctx, id, "control-class"))
	if f.records(id).task == before.task {
		f.t.Fatalf("the task reader missed a new classification of %s", id)
	}
	control := id + "-control"
	f.must(f.st.CreateJob(f.ctx, core.Job{ID: control, TaskID: id, Stage: core.StageVerify, State: core.JobPending}))
	f.must(storetest.CreateWorkOrder(f.ctx, f.st, core.WorkOrder{ID: control, JobID: control, TaskID: id, Stage: core.StageVerify}))
	ordered := f.records(id)
	if len(ordered.orderIDs) != len(before.orderIDs)+1 || ordered.orders == before.orders || ordered.jobs == before.jobs {
		f.t.Fatalf("the order and job readers missed the control order of %s: %+v", id, ordered.orderIDs)
	}
	f.must(f.st.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: recover66414Marker}))
	if after := f.records(id); after.events != ordered.events+1 || after.eventLog == ordered.eventLog {
		f.t.Fatalf("the event reader missed the control event of %s: %d events, want %d", id, after.events, ordered.events+1)
	}
}

// A released risk order between plan approval and dispatch offers both order
// recovery and task redispatch, and the route runs the first one only. It is
// the one pair that a task can reach: a round recovery comes from a different
// next action, which offers neither of the others.
func TestTaskRecover66414OrderFirst(t *testing.T) {
	f := recover66414New(t)
	const id = "recover-first"
	riskID := f.approvalGap(id)
	claim := core.WorkOrderClaim{ClaimantID: "run:risk-agent", SessionID: "risk-session", ClientToken: "risk-token", Agent: "claude-code", Model: "risk-model", Lease: time.Hour, ExecutionTimeout: time.Hour}
	_, err := storetest.ClaimWorkOrder(f.ctx, f.st, riskID, claim)
	f.must(err)
	_, err = storetest.ReleaseWorkerClaim(f.ctx, f.st, riskID, "", core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "stopped early", Outcome: core.WorkOrderOutcomeReleased})
	f.must(err)
	stopped := f.order(riskID)
	if stopped.State != core.WorkOrderQueued || !stopped.RetrySuppressed || stopped.LastAttemptOutcome != core.WorkOrderOutcomeReleased ||
		stopped.Checkpoint != nil || !stopped.NextRetryAt.IsZero() || !stopped.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("released risk order = %+v, want a plain stopped order", stopped)
	}
	f.requireQueuedForImplementation(id)

	action := f.action(id)
	if action.Kind != nextaction.KindStalled || action.Details.StallReason != nextaction.StallRetrySuppressed {
		t.Fatalf("next action = %s/%q, want stalled/retry_suppressed", action.Kind, action.Details.StallReason)
	}
	recoverAt := recover66414Choice(action, "recover", "/v1/work-orders/"+riskID+"/recover")
	redispatchAt := recover66414Choice(action, "redispatch", "/v1/tasks/"+id+"/redispatch")
	if recoverAt < 0 || redispatchAt < 0 || recoverAt > redispatchAt {
		t.Fatalf("choices = %+v, want order recovery and then task redispatch", action.Choices)
	}

	// redispatched counts the recovery events of this order and request.
	redispatched := func() int {
		t.Helper()
		events, err := f.st.ListEvents(f.ctx, id)
		f.must(err)
		n := 0
		for _, event := range events {
			if event.Kind != "work_order.redispatched" {
				continue
			}
			var payload struct {
				WorkOrderID string `json:"work_order_id"`
				RequestID   string `json:"request_id"`
			}
			f.must(json.Unmarshal(event.Payload, &payload))
			if event.JobID != stopped.JobID || payload.WorkOrderID != riskID || payload.RequestID != "recover-first-1" {
				t.Fatalf("recovery event = %+v %s, want order %s and its request", event, event.Payload, riskID)
			}
			n++
		}
		return n
	}
	if n := redispatched(); n != 0 {
		t.Fatalf("recovery events before the request = %d, want 0", n)
	}

	rec := doTaskRecoverRequest(f.server, id, `{"request_id":"recover-first-1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("order first: got %d want 200 body=%s", rec.Code, rec.Body)
	}
	// Decode reads the first value, so a second act that also answered is
	// named by the enqueue check below.
	var returned core.WorkOrder
	f.must(json.NewDecoder(rec.Body).Decode(&returned))
	if returned.ID != riskID || returned.State != core.WorkOrderQueued {
		t.Fatalf("returned order = %s/%s, want %s/queued", returned.ID, returned.State, riskID)
	}
	recovered := f.order(riskID)
	if recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || recovered.LastAttemptOutcome != "" || recovered.RedispatchCount != stopped.RedispatchCount+1 {
		t.Fatalf("recovered order = %+v, want it queued, cleared and counted once", recovered)
	}
	jobs, err := f.st.ListJobs(f.ctx, id)
	f.must(err)
	at := slices.IndexFunc(jobs, func(job core.Job) bool { return job.ID == stopped.JobID })
	if at < 0 || jobs[at].State != core.JobPending {
		t.Fatalf("jobs = %+v, want %s pending", jobs, stopped.JobID)
	}
	if n := redispatched(); n != 1 {
		t.Fatalf("recovery events after the request = %d, want 1", n)
	}
	if n := f.count("enqueue " + id); n != 0 {
		t.Fatalf("unexpected task enqueue after order recovery: %q", *f.calls)
	}
	if len(*f.calls) != 0 {
		t.Fatalf("unexpected dispatch wake after order recovery: %q", *f.calls)
	}
	f.requireQueuedForImplementation(id)
	f.requireRecorders(id)
}

// A queued task whose open order nobody can claim offers redispatch and no
// order recovery, and the route puts the task back in the queue.
func TestTaskRecover66414QueuedRedispatch(t *testing.T) {
	server, _, ctx := newTaskRecoverTestServer(t)
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	server.WorkOrders = &workorder.Service{Store: backend, ConfigProvider: server.ConfigProvider}
	f := recover66414Over(t, server, backend, ctx)
	key := make([]byte, 32)
	_, err := rand.Read(key)
	f.must(err)
	backend.ConfigureGitHubAppKeyEncryptionKey(key)
	_, err = backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor.git", Base: "main"}}})
	f.must(err)
	grant := func(email string, role core.WorkspaceRole) core.IdentityUser {
		t.Helper()
		user, err := backend.ProvisionIdentityUser(ctx, email, email)
		f.must(err)
		granter := store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture", OwnerUserID: user.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
		_, err = backend.GrantWorkspaceRole(granter, email, "demo", role)
		f.must(err)
		return user
	}
	const ownerEmail = "owner@example.test"
	owner := grant(ownerEmail, core.WorkspaceRoleOperator)
	remaining := grant("remaining@example.test", core.WorkspaceRoleOperator)
	companion, err := backend.CreateCompanionConnection(ctx, "demo", store.CompanionConnectionInput{
		Name: "Risk rater", OwnerUserID: owner.ID, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"risk"},
	})
	f.must(err)

	const id = "recover-redispatch"
	riskID := f.approvalGap(id)
	assigner := store.WithActor(ctx, store.Actor{ID: store.UserActorID(remaining.ID), Role: core.ActorUser})
	_, err = taskops.New(backend).SetAssignee(assigner, id, "", companion.ID)
	f.must(err)
	grant(ownerEmail, core.WorkspaceRoleContributor)

	task, err := backend.GetTask(ctx, id)
	f.must(err)
	if task.Assignee == nil || task.Assignee.CompanionID != companion.ID || task.Assignee.CompanionUnavailable != store.CompanionUnavailableOwner {
		t.Fatalf("assignee = %+v, want %s with an unavailable owner", task.Assignee, companion.ID)
	}
	unattempted := f.order(riskID)
	if unattempted.State != core.WorkOrderQueued || unattempted.LastAttemptOutcome != "" || unattempted.RetrySuppressed || unattempted.RecoveryRefusal != "" ||
		!unattempted.NextRetryAt.IsZero() || !unattempted.NextAutomaticRecoveryAt.IsZero() {
		t.Fatalf("risk order = %+v, want a queued order that nobody attempted", unattempted)
	}
	f.requireQueuedForImplementation(id)

	action := f.action(id)
	if action.Kind != nextaction.KindStalled || action.Details.StallReason != nextaction.StallUnclaimable {
		t.Fatalf("next action = %s/%q, want stalled/unclaimable", action.Kind, action.Details.StallReason)
	}
	if recover66414Choice(action, "redispatch", "/v1/tasks/"+id+"/redispatch") < 0 {
		t.Fatalf("choices = %+v, want task redispatch", action.Choices)
	}
	for _, choice := range action.Choices {
		if strings.HasSuffix(choice.Path, "/recover") || strings.Contains(choice.Path, "/review-round/") || choice.ID == "recover" || choice.ID == "record_dispositions" {
			t.Fatalf("choices = %+v, want no order or round recovery", action.Choices)
		}
	}
	if !slices.ContainsFunc(action.Details.Refusals, func(refusal nextaction.Refusal) bool { return refusal.Choice == "recover" && refusal.Text != "" }) {
		t.Fatalf("refusals = %+v, want order recovery withheld with a reason", action.Details.Refusals)
	}

	before := recover66414Text(unattempted)
	rec := doTaskRecoverRequest(f.server, id, `{"request_id":"recover-redispatch-1"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("queued task: got %d want 202 body=%s", rec.Code, rec.Body)
	}
	var returned core.Task
	f.must(json.Unmarshal(rec.Body.Bytes(), &returned))
	if returned.ID != id || returned.State != core.TaskQueued || returned.NextStage != core.StageImplement {
		t.Fatalf("returned task = %s %s/%s, want %s queued/implement", returned.ID, returned.State, returned.NextStage, id)
	}
	f.requireQueuedForImplementation(id)
	if n := f.count("enqueue " + id); n != 1 {
		t.Fatalf("queued task: enqueue calls %d want 1: %q", n, *f.calls)
	}
	if n := f.count("wake " + id); n != 1 {
		t.Fatalf("queued task: wakes %d want 1: %q", n, *f.calls)
	}
	if want := []string{"enqueue " + id, "wake " + id}; !slices.Equal(*f.calls, want) {
		t.Fatalf("queued task: calls %q, want %q", *f.calls, want)
	}
	if after := recover66414Text(f.order(riskID)); after != before {
		t.Fatalf("queued task: risk order changed\nbefore %s\nafter  %s", before, after)
	}

	// With its owner back, the connection claims the same order, and the
	// reading above reports the change.
	grant(ownerEmail, core.WorkspaceRoleOperator)
	_, err = storetest.ClaimWorkOrder(ctx, backend, riskID, core.WorkOrderClaim{
		ClaimantID: "run:companion", SessionID: "companion-session", ClientToken: "companion-token", Agent: "claude-code", Model: "risk-model",
		Lease: time.Hour, ExecutionTimeout: time.Hour, CompanionID: companion.ID, OwnerUserID: owner.ID,
	})
	f.must(err)
	if after := recover66414Text(f.order(riskID)); after == before {
		t.Fatal("the order reader missed the control claim")
	}
}

// reviewed creates a running task whose implementation and review orders are
// complete, ready for the gate that the caller enters. Each order has its own
// session and client token, because a reviewer is never the implementer.
func (f *recover66414Fixture) reviewed(id string) {
	f.t.Helper()
	f.must(f.st.CreateTask(f.ctx, core.Task{
		ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning,
		NextStage: core.StageImplement, MergeApproval: true, ReviewedHeadSHA: "reviewed-head", CreatedAt: time.Now().UTC(),
	}))
	for _, stage := range []core.Stage{core.StageImplement, core.StageReview} {
		orderID := id + "-" + string(stage) + "-1"
		order := core.WorkOrder{ID: orderID, JobID: orderID, TaskID: id, Stage: stage}
		if stage == core.StageReview {
			f.must(storetest.ProjectTaskNextStage(f.ctx, f.st, id, stage))
			order.ReviewRound, order.ReviewSeat = 1, 1
		}
		f.must(f.st.CreateJob(f.ctx, core.Job{ID: orderID, TaskID: id, Stage: stage, State: core.JobPending}))
		f.must(storetest.CreateWorkOrder(f.ctx, f.st, order))
		claimed, err := storetest.ClaimWorkOrder(f.ctx, f.st, orderID, core.WorkOrderClaim{
			ClaimantID: "run:" + orderID, SessionID: orderID + "-session", ClientToken: orderID + "-token", Agent: "codex", Model: "gpt", Lease: time.Hour, ExecutionTimeout: time.Hour,
		})
		f.must(err)
		claimed.State = core.WorkOrderCompleted
		f.must(storetest.UpdateWorkOrder(f.ctx, f.st, claimed, core.WorkOrderCmdSubmitReviewVerdict))
		f.must(f.st.UpdateJob(f.ctx, core.Job{ID: orderID, TaskID: id, Stage: stage, State: core.JobDone}))
	}
}

// recover66414ApproveCommand is the command that the task status prints for an
// offered approve on the review route (cmd/conveyor choiceCommand).
func recover66414ApproveCommand(taskID string, choice nextaction.Choice) string {
	if choice.ID == "approve" && choice.Path == "/v1/tasks/"+taskID+"/review" {
		return "conveyor task approve " + taskID
	}
	return ""
}

// recover66414Commands returns the whole commands that a refusal's next step
// names: its one command, or each alternative of its text.
func recover66414Commands(step *core.RefusalStep) []string {
	if step == nil {
		return nil
	}
	if step.Command != "" {
		return []string{step.Command}
	}
	_, list, _ := strings.Cut(step.Text, ": ")
	return strings.Split(strings.TrimSuffix(list, "."), "; ")
}

// A task at a gate that waits for a person refuses recovery with a code that
// names the gate, changes nothing, and names a command that the gate offers.
func TestTaskRecover66414Gates(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		gate       core.GateKind
		enter      func(*recover66414Fixture, string)
	}{
		{"plan", nextaction.KindPlanApproval, core.GateKindPlanApproval, func(f *recover66414Fixture, id string) {
			f.submitPlan(id, riskpolicy.ModeOff)
		}},
		{"merge", nextaction.KindMergeApproval, core.GateKindMergeApproval, func(f *recover66414Fixture, id string) {
			f.reviewed(id)
			_, err := taskops.New(f.st).Perform(f.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
			f.must(err)
		}},
		{"bounce", nextaction.KindReviewBounceLimit, core.GateKindReviewBounceLimit, func(f *recover66414Fixture, id string) {
			f.reviewed(id)
			// The review bounce that reaches the limit records no source.
			f.must(f.st.AppendEvent(f.ctx, core.Event{TaskID: id, JobID: id + "-review-1", Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"count": 3, "window": 3, "max_bounces": 3})}))
			_, err := taskops.New(f.st).Perform(f.ctx, id, taskops.Command{Kind: core.TaskStageBounceLimit, RecoveryStage: core.StageImplement, ProjectStages: true})
			f.must(err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := recover66414New(t)
			id := "recover-gate-" + tc.name
			tc.enter(f, id)
			task, err := f.st.GetTask(f.ctx, id)
			f.must(err)
			if task.State != core.TaskAwaiting || task.GateKind != tc.gate {
				t.Fatalf("task = %s/%s, want awaiting_human/%s", task.State, task.GateKind, tc.gate)
			}
			if tc.gate == core.GateKindMergeApproval && (!task.MergeApproval || task.ReviewedHeadSHA == "" || task.ApprovalStale) {
				t.Fatalf("merge gate = %+v, want a reviewed head that is not stale", task)
			}
			predecessors := f.records(id)
			if predecessors.orderIDs == nil {
				t.Fatalf("task %s has no predecessor order", id)
			}
			for _, orderID := range predecessors.orderIDs {
				if order := f.order(orderID); order.State != core.WorkOrderCompleted {
					t.Fatalf("predecessor order %s is %s, want completed", orderID, order.State)
				}
			}

			statement := f.request(http.MethodGet, "/v1/tasks/"+id+"/next-action")
			var action nextaction.NextAction
			if err := json.Unmarshal(statement.Body.Bytes(), &action); err != nil || statement.Code != http.StatusOK {
				t.Fatalf("next action: got %d want 200 err=%v body=%s", statement.Code, err, statement.Body)
			}
			if action.Kind != tc.kind {
				t.Fatalf("next action = %s, want %s", action.Kind, tc.kind)
			}
			if tc.kind == nextaction.KindReviewBounceLimit {
				var offered []string
				for _, choice := range action.Choices {
					offered = append(offered, choice.ID+" "+choice.Method+" "+choice.Path)
				}
				route := " POST /v1/tasks/" + id + "/review"
				if want := []string{"approve" + route, "redirect" + route, "reject" + route}; !slices.Equal(offered, want) {
					t.Fatalf("bounce: want approve, redirect, reject on the review route, got %q", offered)
				}
			}
			approveAt := recover66414Choice(action, "approve", "/v1/tasks/"+id+"/review")
			if approveAt < 0 {
				t.Fatalf("%s: choices = %+v, want approve", tc.kind, action.Choices)
			}

			before := f.marked(id)
			if (before.plan != "") != (tc.gate == core.GateKindPlanApproval) {
				t.Fatalf("%s: plan version = %q", tc.kind, before.plan)
			}
			rec := doTaskRecoverRequest(f.server, id, `{"request_id":"recover-gate-1"}`)
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s: got %d want 409 body=%s", tc.kind, rec.Code, rec.Body)
			}
			refusal, ok := core.ParseRefusalBody(rec.Body.Bytes())
			if !ok || refusal.Error != "task_recover_"+tc.kind {
				t.Fatalf("refusal code %q, want task_recover_%s: %s", refusal.Error, tc.kind, rec.Body)
			}

			after := f.records(id)
			if after.interventionCount != before.interventionCount || after.interventions != before.interventions {
				t.Fatalf("%s: gate interventions changed\nbefore %s\nafter  %s", tc.name, before.interventions, after.interventions)
			}
			if task, err = f.st.GetTask(f.ctx, id); err != nil || task.State != core.TaskAwaiting || task.GateKind != tc.gate {
				t.Fatalf("%s: gate = %s/%s err=%v, want it still open", tc.name, task.State, task.GateKind, err)
			}
			f.requireSameTaskOrders(tc.name, before, after)
			f.requireSameEvents(tc.name, before, after)
			if after.jobs != before.jobs || after.plan != before.plan {
				t.Fatalf("%s: job or plan version changed\nbefore %s %s\nafter  %s %s", tc.name, before.jobs, before.plan, after.jobs, after.plan)
			}
			if len(*f.calls) != 0 {
				t.Fatalf("%s: refusal enqueued or woke the task: %q", tc.name, *f.calls)
			}

			want := recover66414ApproveCommand(id, action.Choices[approveAt])
			if commands := recover66414Commands(refusal.NextStep); want == "" || !slices.Contains(commands, want) {
				t.Fatalf("%s: next step lacks offered approval command %q: %q", tc.name, want, commands)
			}

			f.requireReaders(id)
			f.must(f.st.CreateIntervention(f.ctx, core.Intervention{TaskID: id, Action: core.InterventionReject, ReasonCode: "control"}))
			if control := f.records(id); control.interventionCount != before.interventionCount+1 || control.interventions == before.interventions {
				t.Fatalf("%s: the intervention reader missed the control row", tc.name)
			}
			eligible := id + "-eligible"
			f.must(f.st.CreateTask(f.ctx, core.Task{ID: eligible, Workspace: "demo", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}))
			f.requireRecorders(eligible)
		})
	}
}
