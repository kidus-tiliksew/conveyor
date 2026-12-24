package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// citedClaimStore serves a chosen task body and fails one chosen read, so a
// test can change what a claim reads without an act that does not exist.
type citedClaimStore struct {
	store.Store
	store.ContextObservationStore
	body string
	fail string
	err  error
	// beforeClaim runs once between the service's reads and the claim command.
	beforeClaim func()
}

func (s *citedClaimStore) ClaimWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	if act := s.beforeClaim; act != nil {
		s.beforeClaim = nil
		act()
	}
	return s.Store.ClaimWorkOrderCommand(ctx, lease, id, claim)
}

func (s *citedClaimStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.Store.GetTask(ctx, id)
	if s.body != "" {
		task.Body = s.body
	}
	return task, err
}

func (s *citedClaimStore) GetSpecVersion(ctx context.Context, taskID string, version int) (core.SpecVersion, bool, error) {
	if s.fail == "parent plan" {
		return core.SpecVersion{}, false, s.err
	}
	return s.Store.GetSpecVersion(ctx, taskID, version)
}

func (s *citedClaimStore) GetApprovedSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	if s.fail == "approved plan" {
		return core.SpecVersion{}, false, s.err
	}
	return s.Store.GetApprovedSpecVersion(ctx, taskID)
}

func (s *citedClaimStore) ListTaskDesignContextEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	if s.fail == "design attachments" {
		return nil, s.err
	}
	return s.Store.ListTaskDesignContextEvents(ctx, taskID)
}

func (s *citedClaimStore) ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error) {
	if s.fail == "live governance" {
		return nil, s.err
	}
	return s.Store.ListGovernanceDesigns(ctx, repository)
}

type citedClaimFixture struct {
	t       *testing.T
	ctx     context.Context
	store   *citedClaimStore
	service *Service
	order   string
}

// newCitedClaimFixture holds five confirmed decisions, an approved plan that
// cites the fourth, and a queued implement order of a child task with a parent
// plan.
func newCitedClaimFixture(t *testing.T, id string) *citedClaimFixture {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser})
	st := store.NewMemory()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Fixture rule.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		must(err)
		_, err = st.ConfirmDecision(ctx, decision.ID)
		must(err)
	}
	parent := core.Task{ID: id + "-parent", Workspace: "demo", Repo: "app", State: core.TaskRunning, NextStage: core.StageSpec, CreatedAt: time.Now().UTC()}
	must(st.CreateTask(ctx, parent))
	for _, taskID := range []string{parent.ID, id} {
		if taskID == id {
			must(st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, ParentTaskID: parent.ID, OriginSpecVersion: 1, OriginSubID: "child-1", State: core.TaskRunning, NextStage: core.StageImplement, PlanState: core.PlanCompleted, CreatedAt: time.Now().UTC()}))
		}
		spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: taskID, Content: "## Approach\nFollow DEC-4.\n"})
		must(err)
		must(st.ApproveSpecVersion(ctx, taskID, spec.Version))
	}
	job := core.Job{ID: id + "-implement-1", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
	must(st.CreateJob(ctx, job))
	must(storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: job.Stage}))
	bundle, err := pack.Load("")
	must(err)
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Timeout: 4 * time.Hour}}}}
	f := &citedClaimFixture{t: t, ctx: ctx, order: job.ID, store: &citedClaimStore{Store: st, ContextObservationStore: st.(store.ContextObservationStore)}}
	f.service = &Service{Store: f.store, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	return f
}

func (f *citedClaimFixture) claim(session string) (core.WorkOrder, error) {
	return f.service.Claim(f.ctx, f.order, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", SessionID: session, ClientToken: session + "-token", Agent: "codex", Model: "model", Lease: time.Hour})
}

// TestCitedClaimReadFailure fails each read that a claim needs. A claim without
// one of them would save a wrong list, so it must not exist.
func TestCitedClaimReadFailure(t *testing.T) {
	for _, read := range []string{"parent plan", "approved plan", "design attachments", "live governance"} {
		t.Run(read, func(t *testing.T) {
			f := newCitedClaimFixture(t, "cited-read-failure")
			before, err := f.store.ListEvents(f.ctx, "cited-read-failure")
			if err != nil {
				t.Fatal(err)
			}
			f.store.fail, f.store.err = read, errors.New("injected "+read+" failure")
			if claimed, err := f.claim("failed-session"); !errors.Is(err, f.store.err) {
				t.Fatalf("claim with a failed %s read = state %s, %v", read, claimed.State, err)
			}
			order, err := f.store.GetWorkOrder(f.ctx, f.order)
			if err != nil {
				t.Fatal(err)
			}
			after, err := f.store.ListEvents(f.ctx, "cited-read-failure")
			if err != nil {
				t.Fatal(err)
			}
			if order.State != core.WorkOrderQueued || order.AttemptID != "" || len(after) != len(before) {
				t.Fatalf("a failed %s read left state %s, attempt %q, and %d new events", read, order.State, order.AttemptID, len(after)-len(before))
			}
			f.store.fail = ""
			claimed, err := f.claim("good-session")
			if err != nil {
				t.Fatal(err)
			}
			record, found, err := f.store.GetClaimDelivery(f.ctx, claimed.ID, claimed.AttemptID)
			if err != nil || !found || !slices.Equal(record.SelectedIDs, []string{"DEC-4"}) || !record.Parent.Present || record.Parent.Bytes == 0 {
				t.Fatalf("claim after the %s read recovered saved %+v (found=%t), %v", read, record, found, err)
			}
		})
	}
}

// TestCitedClaimLifetime claims one order again after its lease lapses, after a
// release, and after a recovery. Each claim selects from what it reads, each
// attempt keeps its own list, and a submitted order still shows the list of
// its last claim.
func TestCitedClaimLifetime(t *testing.T) {
	f := newCitedClaimFixture(t, "cited-lifetime")
	saved := map[string][]string{}
	claim := func(session, body string, want ...string) core.WorkOrder {
		t.Helper()
		f.store.body = body
		claimed, err := f.claim(session)
		if err != nil {
			t.Fatal(err)
		}
		saved[claimed.AttemptID] = append([]string{}, want...)
		for attempt, ids := range saved {
			record, found, err := f.store.GetClaimDelivery(f.ctx, f.order, attempt)
			if err != nil || !found || record.SelectedIDs == nil || !slices.Equal(record.SelectedIDs, ids) {
				t.Fatalf("after %s attempt %s saved %#v (found=%t), %v; want %v", session, attempt, record.SelectedIDs, found, err, ids)
			}
		}
		if len(saved[claimed.AttemptID]) != len(want) {
			t.Fatalf("%s reused an attempt", session)
		}
		return claimed
	}
	requireRole := func(session string, want, forbidden string) {
		t.Helper()
		contract, err := f.service.Get(f.ctx, f.order, session)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(contract.RolePrompt, want) || strings.Contains(contract.RolePrompt, forbidden) {
			t.Fatalf("%s role lacks %q or holds %q", session, want, forbidden)
		}
	}

	first := claim("first", "DEC-1", "DEC-1", "DEC-4")
	requireRole("first", "- DEC-1: Fixture rule.", "- DEC-2:")
	first.LeaseExpiresAt = time.Now().Add(-time.Minute)
	first.PreparedDelivery = nil
	if err := storetest.For(f.store.Store).UpdateWorkOrder(f.ctx, first); err != nil {
		t.Fatal(err)
	}

	claim("second", "DEC-2", "DEC-2", "DEC-4")
	requireRole("second", "- DEC-2: Fixture rule.", "- DEC-1:")
	if _, err := f.service.ReleaseClaim(f.ctx, core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "second"}, f.order, core.WorkOrderRelease{SessionID: "second", Reason: "The fixture gives the order back.", Outcome: core.WorkOrderOutcomeReleased, Cause: core.WorkOrderReleaseCauseOperatorAction}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Recover(f.ctx, f.order, "lifetime-recovery", "Try again."); err != nil {
		t.Fatal(err)
	}

	// The last claim reads a plan without a citation, and its body cites
	// nothing, so it saves an empty list. An attempt that nobody saved for is
	// absent, which is another answer.
	spec, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: "cited-lifetime", Content: "## Approach\nCite nothing.\n"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.ApproveSpecVersion(f.ctx, "cited-lifetime", spec.Version); err != nil {
		t.Fatal(err)
	}
	third := claim("third", "Nothing to cite.")
	if _, found, err := f.store.GetClaimDelivery(f.ctx, f.order, "attempt-unknown"); err != nil || found {
		t.Fatalf("an unknown attempt has a record: found=%t err=%v", found, err)
	}
	requireRole("third", "cite none of them", "no saved list")
	stored, err := f.store.GetWorkOrder(f.ctx, third.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.State = core.WorkOrderSubmitted
	if err = storetest.For(f.store.Store).UpdateWorkOrder(f.ctx, stored); err != nil {
		t.Fatal(err)
	}
	f.store.body = "The body cites DEC-3 after the submission."
	requireRole("third", "cite none of them", "- DEC-3:")
}

// lapsedLeaseStore refuses a claim that finds a lapsed lease, as the SQL
// stores do.
type lapsedLeaseStore struct{ store.Store }

func (lapsedLeaseStore) RefusesLapsedLease() bool { return true }

// TestCitedClaimableNow holds the claim's reads to the orders that a store can
// grant. An order that a store grants must never be skipped.
func TestCitedClaimableNow(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	past, future := now.Add(-time.Second), now.Add(time.Second)
	person := core.TaskRunClaimantID("owner")
	for _, tc := range []struct {
		name        string
		order       core.WorkOrder
		memory, sql bool
	}{
		{"queued", core.WorkOrder{State: core.WorkOrderQueued}, true, true},
		{"queued with an old blocked time", core.WorkOrder{State: core.WorkOrderQueued, QueueBlockedAt: past}, true, true},
		{"backoff", core.WorkOrder{State: core.WorkOrderQueued, NextRetryAt: future}, false, false},
		{"backoff that ends now", core.WorkOrder{State: core.WorkOrderQueued, NextRetryAt: now}, true, true},
		{"suppressed retries", core.WorkOrder{State: core.WorkOrderQueued, RetrySuppressed: true}, false, false},
		{"passed execution deadline", core.WorkOrder{State: core.WorkOrderQueued, ExecutionDeadline: past}, false, false},
		{"stale", core.WorkOrder{State: core.WorkOrderStale}, true, true},
		{"stale by age after its recoveries", core.WorkOrder{State: core.WorkOrderStale, RetrySuppressed: true, RetrySuppressionReason: core.AutomaticRecoveryExhaustedReason}, true, true},
		{"stale after failed attempts", core.WorkOrder{State: core.WorkOrderStale, RetrySuppressed: true, RetrySuppressionReason: core.AttemptRetriesExhaustedReason}, false, false},
		{"live lease", core.WorkOrder{State: core.WorkOrderClaimed, ClaimantID: person, LeaseExpiresAt: future}, false, false},
		{"lapsed lease", core.WorkOrder{State: core.WorkOrderClaimed, ClaimantID: person, LeaseExpiresAt: past}, true, false},
		{"lapsed lease of an old worker", core.WorkOrder{State: core.WorkOrderClaimed, ClaimantID: "worker", LeaseExpiresAt: past}, false, false},
		{"submitted", core.WorkOrder{State: core.WorkOrderSubmitted}, false, false},
		{"completed", core.WorkOrder{State: core.WorkOrderCompleted}, false, false},
		{"cancelled", core.WorkOrder{State: core.WorkOrderCancelled}, false, false},
		{"timed out", core.WorkOrder{State: core.WorkOrderTimedOut}, false, false},
	} {
		// The service reads an order that is already projected. Both forms must
		// give the same answer.
		for form, order := range map[string]core.WorkOrder{"stored": tc.order, "projected": store.ProjectWorkOrderAt(tc.order, now)} {
			memory := (&Service{Store: store.NewMemory()}).claimableNow(order, core.Task{}, nil, 0, now)
			sql := (&Service{Store: lapsedLeaseStore{}}).claimableNow(order, core.Task{}, nil, 0, now)
			if memory != tc.memory || sql != tc.sql {
				t.Errorf("%s, %s: claimable on memory=%t and SQL=%t, want %t and %t", tc.name, form, memory, sql, tc.memory, tc.sql)
			}
		}
	}
}

// TestCitedClaimableNowTask adds what the task, its orders, and the timeout
// say about the order.
func TestCitedClaimableNowTask(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Second)
	queued := func(stage core.Stage) core.WorkOrder {
		return core.WorkOrder{ID: "target", TaskID: "task", Stage: stage, State: core.WorkOrderQueued}
	}
	held := func(stage core.Stage, lease time.Time) core.WorkOrder {
		return core.WorkOrder{ID: "other", TaskID: "task", Stage: stage, State: core.WorkOrderClaimed, ClaimantID: core.TaskRunClaimantID("other"), LeaseExpiresAt: lease}
	}
	started := func(at time.Time) core.WorkOrder {
		order := queued(core.StageImplement)
		order.ExecutionStartedAt = at
		return order
	}
	resumed := queued(core.StageImplement)
	resumed.QueueBlockedAt = past
	blocked := core.Task{ID: "task", BlockingTaskIDs: []string{"blocker"}}
	released := held(core.StageVerify, time.Time{})
	released.State = core.WorkOrderQueued
	for _, tc := range []struct {
		name    string
		order   core.WorkOrder
		task    core.Task
		other   core.WorkOrder
		timeout time.Duration
		want    bool
	}{
		{name: "implement behind a dependency", order: queued(core.StageImplement), task: blocked},
		{name: "verify behind a dependency", order: queued(core.StageVerify), task: blocked},
		{name: "plan behind a dependency", order: queued(core.StageSpec), task: blocked, want: true},
		{name: "review behind a dependency", order: queued(core.StageReview), task: blocked, want: true},
		{name: "risk behind a dependency", order: queued(core.StageRisk), task: blocked, want: true},
		{name: "implement after the last merge", order: resumed, want: true},
		{name: "implement beside a held verify order", order: queued(core.StageImplement), other: held(core.StageVerify, now.Add(time.Hour))},
		{name: "verify beside a held implement order", order: queued(core.StageVerify), other: held(core.StageImplement, now.Add(time.Hour))},
		{name: "implement beside a held implement order", order: queued(core.StageImplement), other: held(core.StageImplement, now.Add(time.Hour))},
		{name: "verify beside a lapsed implement lease", order: queued(core.StageVerify), other: held(core.StageImplement, past)},
		{name: "implement beside a released verify order", order: queued(core.StageImplement), other: released, want: true},
		{name: "review beside a held seat", order: queued(core.StageReview), other: held(core.StageReview, now.Add(time.Hour)), want: true},
		{name: "review beside a held implement order", order: queued(core.StageReview), other: held(core.StageImplement, now.Add(time.Hour)), want: true},
		{name: "risk beside a held risk order", order: queued(core.StageRisk), other: held(core.StageRisk, now.Add(time.Hour)), want: true},
		{name: "started longer ago than the timeout", order: started(now.Add(-time.Hour)), timeout: time.Hour},
		{name: "started within the timeout", order: started(now.Add(-time.Hour)), timeout: time.Hour + time.Second, want: true},
		{name: "started without a timeout", order: started(now.Add(-time.Hour)), want: true},
	} {
		// The task's orders arrive projected, so a lapsed lease reads as queued.
		others := []core.WorkOrder{store.ProjectWorkOrderAt(tc.order, now), store.ProjectWorkOrderAt(tc.other, now)}
		if got := (&Service{Store: store.NewMemory()}).claimableNow(tc.order, tc.task, others, tc.timeout, now); got != tc.want {
			t.Errorf("%s: claimable=%t, want %t", tc.name, got, tc.want)
		}
	}
}

// savedLists returns the attempts of the fixture's order that hold a saved
// decision list. A refused claim returns no attempt to read by, so the test
// walks the memory store's own records.
func (f *citedClaimFixture) savedLists() []string {
	f.t.Helper()
	records := reflect.Indirect(reflect.ValueOf(f.store.Store)).FieldByName("claimDeliveries")
	if records.Kind() != reflect.Map {
		f.t.Fatalf("%T keeps no saved lists", f.store.Store)
	}
	attempts := []string{}
	for _, key := range records.MapKeys() {
		if key.FieldByName("workOrderID").String() == f.order {
			attempts = append(attempts, key.FieldByName("attemptID").String())
		}
	}
	return attempts
}

func (f *citedClaimFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// state is the stored order and its task's events.
func (f *citedClaimFixture) state() string {
	f.t.Helper()
	order, err := f.store.Store.GetWorkOrder(f.ctx, f.order)
	f.must(err)
	events, err := f.store.ListEvents(f.ctx, order.TaskID)
	f.must(err)
	return string(core.JSONPayload(map[string]any{"order": order, "events": events}))
}

func (f *citedClaimFixture) taskID() string {
	f.t.Helper()
	order, err := f.store.Store.GetWorkOrder(f.ctx, f.order)
	f.must(err)
	return order.TaskID
}

// block makes the fixture's task wait for a new task that has not merged.
func (f *citedClaimFixture) block() string {
	f.t.Helper()
	task := f.taskID()
	blocker := task + "-blocker"
	f.must(f.store.CreateTask(f.ctx, core.Task{ID: blocker, Workspace: "demo", Repo: "app", State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}))
	_, err := f.store.AddTaskDependency(f.ctx, store.DependencyAdditionRequest{TaskID: task, DependsOnTaskID: blocker, RequestID: blocker, Reason: "The fixture waits."})
	f.must(err)
	return blocker
}

func (f *citedClaimFixture) merge(taskID string) {
	f.t.Helper()
	for _, command := range []taskops.Command{
		{Kind: core.TaskDispatchStart}, {Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true},
		{Kind: core.TaskDispatchStart}, {Kind: core.TaskGateMerge}, {Kind: core.TaskInterventionApproveReview}, {Kind: core.TaskMergeConfirm},
	} {
		_, err := taskops.New(f.store.Store).Perform(store.WithActor(f.ctx, store.SystemActor()), taskID, command)
		f.must(err)
	}
}

// add queues one more order of the fixture's task.
func (f *citedClaimFixture) add(stage core.Stage) string {
	f.t.Helper()
	id := f.taskID() + "-" + string(stage) + "-added"
	f.must(f.store.CreateJob(f.ctx, core.Job{ID: id, TaskID: f.taskID(), Stage: stage, State: core.JobPending}))
	f.must(storetest.For(f.store.Store).CreateWorkOrder(f.ctx, core.WorkOrder{ID: id, TaskID: f.taskID(), JobID: id, Stage: stage, CreatedAt: time.Now().UTC().Add(time.Second)}))
	return id
}

// edit changes the stored order.
func (f *citedClaimFixture) edit(id string, change func(*core.WorkOrder)) {
	f.t.Helper()
	order, err := f.store.Store.GetWorkOrder(f.ctx, id)
	f.must(err)
	change(&order)
	f.must(storetest.For(f.store.Store).UpdateWorkOrder(f.ctx, order))
}

// direct claims at the store, past the service and its reads.
func (f *citedClaimFixture) direct(id, session string) (core.WorkOrder, error) {
	return storetest.For(f.store.Store).ClaimWorkOrder(f.ctx, id, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", SessionID: session, ClientToken: session + "-token", Agent: "codex", Model: "model", Lease: time.Hour, ExecutionTimeout: 4 * time.Hour})
}

func refusalText(t *testing.T, err error) string {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("claim = %v, want a refusal", err)
	}
	body, marshalErr := json.Marshal(refusal.Body())
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	return string(body)
}

// TestCitedClaimKeepsTheStoreRefusal claims an order that nobody can claim
// now, once with healthy reads and once with each read broken. Every answer is
// the refusal that the store gives by itself, and no claim saves a list.
func TestCitedClaimKeepsTheStoreRefusal(t *testing.T) {
	// beside queues a later order of the stage while the first one is held.
	beside := func(lease time.Duration) func(*citedClaimFixture) {
		return func(f *citedClaimFixture) {
			_, err := f.direct(f.order, "holder-session")
			f.must(err)
			f.edit(f.order, func(o *core.WorkOrder) { o.LeaseExpiresAt = time.Now().UTC().Add(lease) })
			f.order = f.add(core.StageImplement)
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(*citedClaimFixture)
		code    string
		// writes is true when the store itself saves the end of the attempt
		// with its refusal.
		writes bool
	}{
		{"unmerged dependency", func(f *citedClaimFixture) { f.block() }, store.RefusalDependenciesUnmerged, false},
		{"held order of the stage", beside(time.Hour), store.RefusalSameStageClaimActive, false},
		{"lapsed lease of the held order", beside(-time.Hour), store.RefusalSameStageClaimActive, false},
		{"passed deadline of a started order", func(f *citedClaimFixture) {
			f.edit(f.order, func(o *core.WorkOrder) { o.ExecutionStartedAt = time.Now().Add(-5 * time.Hour) })
		}, store.RefusalExecutionDeadlinePassed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alone := newCitedClaimFixture(t, "cited-refusal")
			tc.prepare(alone)
			_, err := alone.direct(alone.order, "refused-session")
			want := refusalText(t, err)
			if store.RefusalCode(err) != tc.code {
				t.Fatalf("the store refuses with %s, want %s", want, tc.code)
			}
			for _, read := range []string{"", "parent plan", "approved plan", "design attachments", "live governance"} {
				f := newCitedClaimFixture(t, "cited-refusal")
				tc.prepare(f)
				before := f.state()
				f.store.fail, f.store.err = read, errors.New("injected "+read+" failure")
				_, err := f.claim("refused-session")
				if errors.Is(err, f.store.err) {
					t.Fatalf("the claim reads the %s: %v", read, err)
				}
				if got := refusalText(t, err); got != want {
					t.Fatalf("with a broken %q read the claim answers %s, want %s", read, got, want)
				}
				if lists := f.savedLists(); len(lists) != 0 {
					t.Fatalf("the refused claim saved a list for %q", lists)
				}
				if after := f.state(); !tc.writes && after != before {
					t.Fatalf("the refused claim left\n%s\nwant\n%s", after, before)
				}
			}
		})
	}
}

// TestCitedClaimAfterTheLastMerge claims an order whose dependency has merged.
// Its old blocked time says nothing, so the claim reads and is granted.
func TestCitedClaimAfterTheLastMerge(t *testing.T) {
	f := newCitedClaimFixture(t, "cited-merged")
	f.merge(f.block())
	f.edit(f.order, func(o *core.WorkOrder) { o.QueueBlockedAt = time.Now().UTC().Add(-time.Hour) })
	for _, read := range []string{"parent plan", "approved plan", "design attachments", "live governance"} {
		f.store.fail, f.store.err = read, errors.New("injected "+read+" failure")
		if _, err := f.claim("broken-session"); !errors.Is(err, f.store.err) {
			t.Fatalf("claim with a broken %s read = %v, want that failure", read, err)
		}
	}
	f.store.fail = ""
	claimed, err := f.claim("granted-session")
	f.must(err)
	record, found, err := f.store.GetClaimDelivery(f.ctx, claimed.ID, claimed.AttemptID)
	if err != nil || !found || !slices.Equal(record.SelectedIDs, []string{"DEC-4"}) {
		t.Fatalf("the granted claim saved %+v (found=%t), %v", record, found, err)
	}
}

// TestCitedClaimRace lets the last dependency merge after the service has
// skipped its reads. The claim ends as retryable and saves nothing, and the
// next one is granted.
func TestCitedClaimRace(t *testing.T) {
	f := newCitedClaimFixture(t, "cited-race")
	blocker := f.block()
	var merged string
	f.store.beforeClaim = func() {
		f.merge(blocker)
		merged = f.state()
	}
	if claimed, err := f.claim("early-session"); !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("claim during the merge = state %s, %v; want retryable", claimed.State, err)
	}
	if lists := f.savedLists(); len(lists) != 0 {
		t.Fatalf("the failed claim saved a list for %q", lists)
	}
	if after := f.state(); merged == "" || after != merged {
		t.Fatalf("the failed claim left\n%s\nwant\n%s", after, merged)
	}
	claimed, err := f.claim("next-session")
	f.must(err)
	if lists := f.savedLists(); !slices.Equal(lists, []string{claimed.AttemptID}) {
		t.Fatalf("the next claim saved lists for %q, want only %q", lists, claimed.AttemptID)
	}
}

// TestCitedClaimOfAnAnsweredSeat claims a review seat whose verdict is
// recorded. Such a seat is completed, so GitHub is not called and the store's
// refusal arrives.
func TestCitedClaimOfAnAnsweredSeat(t *testing.T) {
	f := newCitedClaimFixture(t, "cited-answered")
	f.must(storetest.ProjectTaskNextStage(f.ctx, f.store.Store, f.taskID(), core.StageReview))
	f.order = f.add(core.StageReview)
	f.edit(f.order, func(o *core.WorkOrder) {
		o.ReviewRound, o.ReviewSeat, o.BaselineSHA, o.HeadSHA = 1, 1, strings.Repeat("a", 40), strings.Repeat("b", 40)
	})
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "org/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Timeout: 4 * time.Hour}}}}
	f.service.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	reads := 0
	f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		reads++
		return "", errors.New("GitHub is down")
	}
	if _, err := f.claim("first-session"); store.RefusalCode(err) != "review_diff_unavailable" || reads != 1 {
		t.Fatalf("claim of the open seat = %v after %d diff reads, want the failed read", err, reads)
	}
	claimed, err := f.direct(f.order, "reviewer-session")
	f.must(err)
	claimed.State = core.WorkOrderCompleted
	f.must(storetest.For(f.store.Store).UpdateWorkOrder(f.ctx, claimed, core.WorkOrderCmdSubmitReviewVerdict))
	f.must(storetest.For(f.store.Store).AcceptReviewDecision(store.WithActor(f.ctx, store.SystemActor()), core.ReviewDecision{TaskID: claimed.TaskID, JobID: claimed.JobID, ReviewWorkOrderID: claimed.ID, ReviewRound: 1, ReviewSeat: 1, Verdict: "approve", ReasonCode: "verified", Summary: "The fixture approves."}))
	if _, err := f.claim("late-session"); store.RefusalCode(err) != store.RefusalReviewVerdictRecorded || reads != 1 {
		t.Fatalf("claim of the answered seat = %v after %d diff reads, want %s and no new read", err, reads, store.RefusalReviewVerdictRecorded)
	}
}
