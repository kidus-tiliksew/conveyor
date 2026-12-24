package workorder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// citedClaimStore serves a chosen task body and fails one chosen read, so a
// test can change what a claim reads without an act that does not exist.
type citedClaimStore struct {
	store.Store
	store.ContextObservationStore
	body string
	fail string
	err  error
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
			memory := (&Service{Store: store.NewMemory()}).claimableNow(order, now)
			sql := (&Service{Store: lapsedLeaseStore{}}).claimableNow(order, now)
			if memory != tc.memory || sql != tc.sql {
				t.Errorf("%s, %s: claimable on memory=%t and SQL=%t, want %t and %t", tc.name, form, memory, sql, tc.memory, tc.sql)
			}
		}
	}
}
