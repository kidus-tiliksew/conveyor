package httpapi

// Which permission each work-order recovery route and the review gate route
// asks for, and where a recovery request's ID may come from. Only the route
// table and the recovery handler state these rules (component-work-orders;
// component-http-api). No role holds only one of recover_work and
// operate_gates, so the membership wrapper here withholds one of them from one
// person.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// wo49946cCheck is one workspace permission question and its answer.
type wo49946cCheck struct {
	user, workspace string
	capability      core.Capability
	allowed         bool
}

// wo49946cMembers passes every workspace permission question to the fixture
// once, answers false for the withheld permission of one person, and records
// the question with the answer it gave.
type wo49946cMembers struct {
	*membershipFixture
	mu       sync.Mutex
	user     string
	withheld core.Capability
	checks   []wo49946cCheck
}

// answer masks and records one answer. The caller holds m.mu.
func (m *wo49946cMembers) answer(user, workspace string, capability core.Capability, allowed bool) bool {
	if user == m.user && capability == m.withheld {
		allowed = false
	}
	m.checks = append(m.checks, wo49946cCheck{user: user, workspace: workspace, capability: capability, allowed: allowed})
	return allowed
}

func (m *wo49946cMembers) AuthorizeWorkspace(ctx context.Context, user, workspace string, capability core.Capability) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	allowed, err := m.membershipFixture.AuthorizeWorkspace(ctx, user, workspace, capability)
	if err != nil {
		return false, err
	}
	return m.answer(user, workspace, capability, allowed), nil
}

func (m *wo49946cMembers) AuthorizeWorkspaceUsers(ctx context.Context, users []string, workspace string, capability core.Capability) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	answers, err := m.membershipFixture.AuthorizeWorkspaceUsers(ctx, users, workspace, capability)
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		answers[user] = m.answer(user, workspace, capability, answers[user])
	}
	return answers, nil
}

func (m *wo49946cMembers) AuthorizeWorkspaceCapabilities(ctx context.Context, user, workspace string, capabilities []core.Capability) (map[core.Capability]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	answers, err := m.membershipFixture.AuthorizeWorkspaceCapabilities(ctx, user, workspace, capabilities)
	if err != nil {
		return nil, err
	}
	for _, capability := range capabilities {
		answers[capability] = m.answer(user, workspace, capability, answers[capability])
	}
	return answers, nil
}

// withhold takes one permission from one person. An empty person gives every
// permission back.
func (m *wo49946cMembers) withhold(user string, capability core.Capability) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.user, m.withheld = user, capability
}

func (m *wo49946cMembers) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checks = nil
}

// requireLast checks the last permission question since the last reset, and
// the answer it got.
func (m *wo49946cMembers) requireLast(t *testing.T, want wo49946cCheck) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.checks) == 0 {
		t.Fatalf("no permission was asked, want last %+v", want)
	}
	if last := m.checks[len(m.checks)-1]; last != want {
		t.Fatalf("last permission asked = %+v, want %+v (all: %+v)", last, want, m.checks)
	}
}

// wo49946cRecords holds whole stored records by name, as copies that share no
// memory with the store.
type wo49946cRecords map[string]any

// wo49946cRead reads every record of the named tasks that a call in these
// tests can write.
func wo49946cRead(t *testing.T, ctx context.Context, st store.Store, tasks ...string) wo49946cRecords {
	t.Helper()
	out := wo49946cRecords{}
	keep := func(name string) func(any, error) {
		return func(value any, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			out[name] = taskRouteRulesCopy(value)
		}
	}
	keep("artifacts")(st.ListArtifacts(ctx))
	for _, task := range tasks {
		keep(task + " task")(st.GetTask(ctx, task))
		keep(task + " orders")(st.ListTaskWorkOrdersStored(ctx, task))
		keep(task + " order snapshots")(st.ListTaskWorkOrdersSnapshot(ctx, task))
		keep(task + " events")(st.ListEvents(ctx, task))
		keep(task + " interventions")(st.ListInterventions(ctx, task))
		keep(task + " ratings")(st.ListTaskRiskRatings(ctx, task))
		keep(task + " risk orders")(st.ListTaskRiskOrders(ctx, task))
		keep(task + " review seats")(st.ListReviewRoundSeats(ctx, task))
		keep(task + " findings")(st.ListTaskFindings(ctx, task))
		plan, stored, err := st.GetLatestSpecVersion(ctx, task)
		keep(task+" plan")(plan, err)
		out[task+" plan stored"] = stored
		jobs, err := st.ListJobs(ctx, task)
		keep(task+" jobs")(jobs, err)
		for _, job := range jobs {
			// The memory store answers a job without a transcript with a
			// plain error, so the error text is the record.
			transcript, err := st.GetTranscript(ctx, job.ID)
			if err != nil {
				out[job.ID+" transcript"] = err.Error()
				continue
			}
			keep(job.ID+" transcript")(transcript, nil)
		}
	}
	return out
}

// changed names the records that differ from an earlier read.
func (r wo49946cRecords) changed(after wo49946cRecords) []string {
	names := []string{}
	for name := range r {
		if !reflect.DeepEqual(r[name], after[name]) {
			names = append(names, name)
		}
	}
	for name := range after {
		if _, ok := r[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

const (
	wo49946cMaintainer = "maintainer"
	wo49946cDirection  = "Proceed with the amendment."
)

// wo49946cRoute is one seeded task behind the real router, with a member of
// each role.
type wo49946cRoute struct {
	ctx     context.Context
	st      store.Store
	members *wo49946cMembers
	handler http.Handler
	task    string
	order   string
	// path and body are the route's request. header is its idempotency key.
	path, body, header string
}

func (f *wo49946cRoute) records(t *testing.T) wo49946cRecords {
	t.Helper()
	return wo49946cRead(t, f.ctx, f.st, f.task)
}

func (f *wo49946cRoute) stored(t *testing.T) core.WorkOrder {
	t.Helper()
	order, err := f.st.GetWorkOrder(f.ctx, f.order)
	requireOKHTTP(t, err)
	return taskRouteRulesCopy(order)
}

// send posts the route's request as one person. Only this request's
// permission questions stay recorded.
func (f *wo49946cRoute) send(user string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, f.path+"?workspace_id=demo", strings.NewReader(f.body))
	request.Header.Set("Authorization", "Bearer pat-"+user)
	request.Header.Set("Content-Type", "application/json")
	if f.header != "" {
		request.Header.Set("X-Idempotency-Key", f.header)
	}
	f.members.reset()
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	return response
}

// serve puts the wrapper and the roles in front of a server for workspace
// demo.
func (f *wo49946cRoute) serve(server *Server) {
	f.members = &wo49946cMembers{membershipFixture: &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}}, roles: map[string]map[string]core.WorkspaceRole{}}}
	credentials := staticCredentialVerifier{}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer} {
		user := string(role)
		f.members.roles[user] = map[string]core.WorkspaceRole{"demo": role}
		credentials["pat-"+user] = f41292Person(user)
	}
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour}, nil
	}
	server.Workspace, server.BearerToken = "demo", ""
	server.Workspaces, server.Memberships, server.Credentials = f.members, f.members, credentials
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: f.st, ConfigProvider: provider}
	f.handler = server.Handler()
}

// newWo49946cRoute seeds a running task with one implementation order that a
// session holds.
func newWo49946cRoute(t *testing.T, id string) *wo49946cRoute {
	t.Helper()
	f := &wo49946cRoute{st: store.NewMemory(), ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), task: id, order: id + "-implement-1"}
	now := time.Now().UTC()
	requireOKHTTP(t, f.st.CreateTask(f.ctx, core.Task{ID: f.task, Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}))
	requireOKHTTP(t, f.st.CreateJob(f.ctx, core.Job{ID: f.order, TaskID: f.task, Stage: core.StageImplement, State: core.JobPending}))
	requireOKHTTP(t, storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{ID: f.order, TaskID: f.task, JobID: f.order, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}))
	_, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, f.order, core.WorkOrderClaim{SessionID: "held-session", ClientToken: "held-token", ClaimantID: "holder", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOKHTTP(t, err)
	f.serve(NewServer(f.st))
	return f
}

// newWo49946cRecover requeues the order after a cancelled attempt, which is
// where a person's recovery applies.
func newWo49946cRecover(t *testing.T) *wo49946cRoute {
	t.Helper()
	f := newWo49946cRoute(t, "wo49946c-recover")
	_, err := storetest.For(f.st).ReleaseWorkerClaim(f.ctx, f.order, "holder", core.WorkOrderRelease{SessionID: "held-session", Outcome: core.WorkOrderOutcomeCancelled, Reason: "the session ended"})
	requireOKHTTP(t, err)
	if order := f.stored(t); order.State != core.WorkOrderQueued || !order.RetrySuppressed || order.OperatorDirection != "" {
		t.Fatalf("seeded order = %+v, want one that waits for a person's recovery", order)
	}
	f.path = "/v1/work-orders/" + f.order + "/recover"
	f.body = `{"request_id":"wo49946c-recover-1","direction":"` + wo49946cDirection + `"}`
	return f
}

func newWo49946cPreempt(t *testing.T) *wo49946cRoute {
	t.Helper()
	f := newWo49946cRoute(t, "wo49946c-preempt")
	f.path = "/v1/work-orders/" + f.order + "/preempt"
	f.body, f.header = `{"reason":"replace the session"}`, "wo49946c-preempt-1"
	return f
}

func newWo49946cRedispatch(t *testing.T) *wo49946cRoute {
	t.Helper()
	f := newWo49946cRoute(t, "wo49946c-redispatch")
	f.path, f.body = "/v1/tasks/"+f.task+"/redispatch", `{}`
	return f
}

// newWo49946cReview seeds a task at the gate where a person decides on a
// contested plan.
func newWo49946cReview(t *testing.T) *wo49946cRoute {
	t.Helper()
	f := &wo49946cRoute{}
	var server *Server
	f.ctx, f.st, server, f.task, f.order = newPlanRevisionReviewServer(t)
	f.serve(server)
	f.path = "/v1/tasks/" + f.task + "/review"
	f.body = `{"action":"redirect","reason_code":"` + dispatch.PlanRevisionApprovedReasonCode + `","comment":"Keep compatibility."}`
	return f
}

// requireRecovered checks the recovery's answer and its effect, and that a
// repeat answers the same without a second recovery.
func (f *wo49946cRoute) requireRecovered(t *testing.T, response *httptest.ResponseRecorder, before wo49946cRecords) {
	t.Helper()
	var answer core.WorkOrder
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &answer) != nil || answer.ID != f.order || answer.State != core.WorkOrderQueued {
		t.Fatalf("recover status=%d body=%s, want 200 with the queued order", response.Code, response.Body)
	}
	order := f.stored(t)
	if order.State != core.WorkOrderQueued || order.RetrySuppressed || order.RedispatchCount != 1 || order.OperatorDirection != wo49946cDirection {
		t.Fatalf("recovered order = %+v, want it queued for a claim with the person's direction", order)
	}
	if changed := before.changed(f.records(t)); !slices.Contains(changed, f.task+" orders") || !slices.Contains(changed, f.task+" events") {
		t.Fatalf("recovery changed %v, want the order and its events", changed)
	}
	if repeat := f.send(wo49946cMaintainer); repeat.Code != http.StatusOK {
		t.Fatalf("repeated recover status=%d body=%s, want 200", repeat.Code, repeat.Body)
	}
	if again := f.stored(t); !reflect.DeepEqual(again, order) {
		t.Fatalf("repeated recover changed the order: %+v, want %+v", again, order)
	}
}

// requirePreempted checks the same for the act that ends a live claim.
func (f *wo49946cRoute) requirePreempted(t *testing.T, response *httptest.ResponseRecorder, before wo49946cRecords) {
	t.Helper()
	var answer store.WorkOrderPreemptResult
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &answer) != nil || answer.WorkOrder.ID != f.order || answer.WorkOrder.State != core.WorkOrderQueued || answer.RevokedSessionID != "held-session" {
		t.Fatalf("preempt status=%d body=%s, want 200 with the queued order and the ended session", response.Code, response.Body)
	}
	order := f.stored(t)
	if order.State != core.WorkOrderQueued || order.SessionID != "" || order.LastAttemptOutcome != core.WorkOrderOutcomePreempted {
		t.Fatalf("preempted order = %+v, want it queued without its session", order)
	}
	if changed := before.changed(f.records(t)); !slices.Contains(changed, f.task+" orders") || !slices.Contains(changed, f.task+" events") {
		t.Fatalf("preempt changed %v, want the order and its events", changed)
	}
	if repeat := f.send(wo49946cMaintainer); repeat.Code != http.StatusOK {
		t.Fatalf("repeated preempt status=%d body=%s, want 200", repeat.Code, repeat.Body)
	}
	if again := f.stored(t); !reflect.DeepEqual(again, order) {
		t.Fatalf("repeated preempt changed the order: %+v, want %+v", again, order)
	}
}

// requireActive checks the handler's own refusal for a task that already runs,
// which writes nothing.
func (f *wo49946cRoute) requireActive(t *testing.T, response *httptest.ResponseRecorder, before wo49946cRecords) {
	t.Helper()
	want, got := map[string]any{}, map[string]any{}
	requireOKHTTP(t, json.Unmarshal([]byte(f41292JSON(t, core.TaskAlreadyActive(f.task).Body())), &want))
	if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("redispatch status=%d body=%s, want 409 with %v", response.Code, response.Body, want)
	}
	if changed := before.changed(f.records(t)); len(changed) != 0 {
		t.Fatalf("redispatch of a running task changed %v", changed)
	}
}

// requireReplanned checks the approved plan change: the task goes back to
// planning and the contested order ends.
func (f *wo49946cRoute) requireReplanned(t *testing.T, response *httptest.ResponseRecorder, before wo49946cRecords) {
	t.Helper()
	var answer struct {
		Task core.Task `json:"task"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &answer) != nil || answer.Task.ID != f.task || answer.Task.State != core.TaskQueued {
		t.Fatalf("review status=%d body=%s, want 202 with the queued task", response.Code, response.Body)
	}
	task, err := f.st.GetTask(f.ctx, f.task)
	requireOKHTTP(t, err)
	if task.State != core.TaskQueued || task.NextStage != core.StageSpec {
		t.Fatalf("task after the review = %s at %s, want it queued for planning", task.State, task.NextStage)
	}
	if order := f.stored(t); order.State != core.WorkOrderCancelled {
		t.Fatalf("contested order = %s, want it cancelled", order.State)
	}
	if changed := before.changed(f.records(t)); !slices.Contains(changed, f.task+" interventions") {
		t.Fatalf("review changed %v, want the person's decision recorded", changed)
	}
}

// Each route asks last for its own permission. A person without it gets the
// one workspace refusal and changes nothing. A maintainer who lacks only the
// other permission reaches the handler (component-work-orders;
// component-http-api; req-accounts-and-membership REQ-5).
func TestWO49946cRoutes(t *testing.T) {
	roles := func(names ...core.WorkspaceRole) []string {
		out := []string{}
		for _, name := range names {
			out = append(out, string(name))
		}
		return out
	}
	recoverRoles := roles(core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor)
	for _, route := range []struct {
		name         string
		setup        func(*testing.T) *wo49946cRoute
		right, other core.Capability
		refused      []string
		admitted     func(*wo49946cRoute, *testing.T, *httptest.ResponseRecorder, wo49946cRecords)
	}{
		{"recover", newWo49946cRecover, core.CapabilityRecoverWork, core.CapabilityOperateGates, recoverRoles, (*wo49946cRoute).requireRecovered},
		{"preempt", newWo49946cPreempt, core.CapabilityRecoverWork, core.CapabilityOperateGates, recoverRoles, (*wo49946cRoute).requirePreempted},
		{"redispatch", newWo49946cRedispatch, core.CapabilityRecoverWork, core.CapabilityOperateGates, recoverRoles, (*wo49946cRoute).requireActive},
		{"review", newWo49946cReview, core.CapabilityOperateGates, core.CapabilityRecoverWork, roles(core.WorkspaceRoleContributor), (*wo49946cRoute).requireReplanned},
	} {
		admit := func(t *testing.T, f *wo49946cRoute) {
			t.Helper()
			before := f.records(t)
			response := f.send(wo49946cMaintainer)
			f.members.requireLast(t, wo49946cCheck{user: wo49946cMaintainer, workspace: "demo", capability: route.right, allowed: true})
			route.admitted(f, t, response, before)
		}
		for _, user := range append(slices.Clone(route.refused), wo49946cMaintainer) {
			t.Run(route.name+"/refused "+user, func(t *testing.T) {
				f := route.setup(t)
				if user == wo49946cMaintainer {
					f.members.withhold(user, route.right)
				}
				before := f.records(t)
				response := f.send(user)
				f.members.requireLast(t, wo49946cCheck{user: user, workspace: "demo", capability: route.right})
				if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() {
					t.Fatalf("status=%d body=%q, want 404 with exactly %q", response.Code, response.Body, canonicalWorkspaceNotFoundBody())
				}
				if changed := before.changed(f.records(t)); len(changed) != 0 {
					t.Fatalf("refused request changed %v", changed)
				}
				// The same request of a maintainer who holds every permission
				// of the role reaches the handler.
				f.members.withhold("", "")
				admit(t, f)
			})
		}
		t.Run(route.name+"/admitted without "+string(route.other), func(t *testing.T) {
			f := route.setup(t)
			f.members.withhold(wo49946cMaintainer, route.other)
			admit(t, f)
		})
	}
}

// A recovery without a request ID in its body takes the ID from the
// X-Idempotency-Key header, and a repeat of the header recovers nothing twice
// (component-work-orders).
func TestWO49946cRecoverHeader(t *testing.T) {
	const key = "wo49946c-header-key"
	f := newWo49946cRecover(t)
	f.body, f.header = `{"direction":"`+wo49946cDirection+`"}`, key
	recoveries := func() []core.Event {
		t.Helper()
		events, err := f.st.ListEvents(f.ctx, f.task)
		requireOKHTTP(t, err)
		out := []core.Event{}
		for _, event := range events {
			if event.Kind == "work_order.redispatched" {
				out = append(out, taskRouteRulesCopy(event))
			}
		}
		return out
	}
	if events := recoveries(); len(events) != 0 {
		t.Fatalf("recovery events before the request = %+v", events)
	}
	if response := f.send(wo49946cMaintainer); response.Code != http.StatusOK {
		t.Fatalf("recover with only the header: status=%d body=%s, want 200", response.Code, response.Body)
	}
	first, order := recoveries(), f.stored(t)
	if len(first) != 1 {
		t.Fatalf("recovery events = %+v, want one", first)
	}
	var payload struct {
		WorkOrderID string `json:"work_order_id"`
		RequestID   string `json:"request_id"`
	}
	requireOKHTTP(t, json.Unmarshal(first[0].Payload, &payload))
	if payload.WorkOrderID != f.order || payload.RequestID != key {
		t.Fatalf("recovery event = %s, want order %s with request_id %s", first[0].Payload, f.order, key)
	}
	if response := f.send(wo49946cMaintainer); response.Code != http.StatusOK {
		t.Fatalf("repeat of the header: status=%d body=%s, want 200", response.Code, response.Body)
	}
	if again := recoveries(); !reflect.DeepEqual(again, first) {
		t.Fatalf("recovery events after the repeat = %+v, want %+v", again, first)
	}
	if again := f.stored(t); !reflect.DeepEqual(again, order) {
		t.Fatalf("repeat changed the order: %+v, want %+v", again, order)
	}
}
