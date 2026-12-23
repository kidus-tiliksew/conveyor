package workorder

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func companionAdmissionFixture(t *testing.T) (store.Backend, context.Context, store.IssuedCompanionConnection, string) {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	system := store.WithActor(t.Context(), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, "alpha"), &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Admission", Email: "owner@example.test", DisplayName: "Owner"}, "admission-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(system, "admission-owner")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	operator, err := st.ProvisionIdentityUser(ownerCtx, "operator@example.test", "Operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GrantWorkspaceRole(ownerCtx, "operator@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	opCtx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(operator.ID), Role: core.ActorUser}), "alpha")
	issued, err := st.CreateCompanionConnection(opCtx, "alpha", store.CompanionConnectionInput{Name: "Claimer", OwnerUserID: operator.ID, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement", "plan"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceCompanionRoster(opCtx, "alpha", issued.ID, []store.CompanionAgentInput{{Handle: "builder", DisplayName: "Builder"}}); err != nil {
		t.Fatal(err)
	}
	return st, opCtx, issued, operator.ID
}

// TestCompanionClaimAdmission proves the service boundary: a person's claim
// keeps no Companion attribution whatever its caller set; a Companion claim
// takes its identity from the trusted context actor, never from client
// input; and the allowlist, assignment, handle, connection, and store
// checks refuse before any side effect (req-companion-connections AC-2.3,
// AC-2.4; component-companions invariants 2 and 5).
func TestCompanionClaimAdmission(t *testing.T) {
	st, opCtx, issued, operator := companionAdmissionFixture(t)
	implement := core.WorkOrder{ID: "o-1", TaskID: "t-1", Stage: core.StageImplement}
	unassigned := core.Task{ID: "t-1", Workspace: "alpha"}
	companionCtx := func(handle string) context.Context {
		return store.WithActor(opCtx, core.CompanionActor(issued.ID, operator, handle))
	}

	person := core.WorkOrderClaim{CompanionID: issued.ID, AgentHandle: "builder", OwnerUserID: operator}
	if err := companionClaimAdmission(opCtx, st, &person, implement, unassigned); err != nil || person.CompanionID != "" || person.AgentHandle != "" || person.OwnerUserID != operator {
		t.Fatalf("a person's claim = %+v err=%v", person, err)
	}
	forged := core.WorkOrderClaim{CompanionID: "cmp_000000000000000000000000", OwnerUserID: "usr_someone"}
	if err := companionClaimAdmission(companionCtx("builder"), st, &forged, implement, unassigned); err != nil ||
		forged.CompanionID != issued.ID || forged.OwnerUserID != operator || forged.AgentHandle != "builder" {
		t.Fatalf("a Companion claim = %+v err=%v", forged, err)
	}
	// A task assigned to the claiming connection admits it; the trusted
	// actor's connection ID decides, never the owner.
	self := core.Task{ID: "t-1", Workspace: "alpha", Assignee: &core.TaskAssignee{CompanionID: issued.ID, Name: issued.Name}}
	if err := companionClaimAdmission(companionCtx(""), st, &core.WorkOrderClaim{}, implement, self); err != nil {
		t.Fatalf("assigned to the claiming connection: %v", err)
	}
	spec := core.WorkOrder{ID: "o-2", TaskID: "t-1", Stage: core.StageSpec}
	if err := companionClaimAdmission(companionCtx(""), st, &core.WorkOrderClaim{}, spec, unassigned); err != nil {
		t.Fatalf("plan admits spec: %v", err)
	}
	for _, c := range []struct {
		name  string
		ctx   context.Context
		st    store.Store
		order core.WorkOrder
		task  core.Task
	}{
		{"review outside the allowlist", companionCtx(""), st, core.WorkOrder{ID: "o-3", TaskID: "t-1", Stage: core.StageReview}, unassigned},
		{"assigned to the owner", companionCtx(""), st, implement, core.Task{ID: "t-1", Workspace: "alpha", Assignee: &core.TaskAssignee{UserID: operator}}},
		{"assigned to another user", companionCtx(""), st, implement, core.Task{ID: "t-1", Workspace: "alpha", Assignee: &core.TaskAssignee{UserID: "usr_other"}}},
		{"assigned to another connection of the owner", companionCtx(""), st, implement, core.Task{ID: "t-1", Workspace: "alpha", Assignee: &core.TaskAssignee{CompanionID: "cmp_000000000000000000000000", CompanionStages: []string{"implement"}}}},
		{"assigned to self outside the allowlist", companionCtx(""), st, core.WorkOrder{ID: "o-3", TaskID: "t-1", Stage: core.StageReview}, self},
		{"unregistered handle", companionCtx("stranger"), st, implement, unassigned},
		{"another workspace", companionCtx(""), st, implement, core.Task{ID: "t-1", Workspace: "beta"}},
		{"store without Companion tables", companionCtx(""), store.NewMemory(), implement, unassigned},
	} {
		claim := core.WorkOrderClaim{}
		if err := companionClaimAdmission(c.ctx, c.st, &claim, c.order, c.task); !errors.Is(err, store.ErrCompanionClaimRefused) {
			t.Fatalf("%s: err=%v", c.name, err)
		}
	}
	// An incomplete companion actor is never installed, so the claim stays
	// a person's claim and carries no attribution.
	incomplete := core.WorkOrderClaim{CompanionID: issued.ID}
	if err := companionClaimAdmission(store.WithActor(opCtx, core.Actor{ID: "companion:x", Role: core.ActorCompanion}), st, &incomplete, implement, unassigned); err != nil || incomplete.CompanionID != "" {
		t.Fatalf("an incomplete actor = %+v err=%v", incomplete, err)
	}
	if _, err := st.RevokeCompanionConnection(opCtx, "alpha", issued.ID); err != nil {
		t.Fatal(err)
	}
	if err := companionClaimAdmission(companionCtx(""), st, &core.WorkOrderClaim{}, implement, unassigned); !errors.Is(err, store.ErrCompanionClaimRefused) {
		t.Fatalf("a revoked connection err=%v", err)
	}
}

// TestCompanionRenewalAdmission binds a renewal to the stored claim
// identity: only the claiming Companion renews its lease, and a Companion
// never renews a person's.
func TestCompanionRenewalAdmission(t *testing.T) {
	companionOrder := core.WorkOrder{ID: "o-1", CompanionID: "cmp_a", OwnerUserID: "usr_op"}
	personOrder := core.WorkOrder{ID: "o-2"}
	companionA := store.WithActor(t.Context(), core.CompanionActor("cmp_a", "usr_op", ""))
	companionB := store.WithActor(t.Context(), core.CompanionActor("cmp_b", "usr_op", ""))
	person := store.WithActor(t.Context(), store.Actor{ID: store.UserActorID("usr_op"), Role: core.ActorUser})
	for _, c := range []struct {
		name  string
		ctx   context.Context
		order core.WorkOrder
		admit bool
	}{
		{"the claiming Companion", companionA, companionOrder, true},
		{"another Companion", companionB, companionOrder, false},
		{"a Companion on a person's order", companionA, personOrder, false},
		{"a person on a Companion's order", person, companionOrder, false},
		{"a person on a person's order", person, personOrder, true},
	} {
		err := companionRenewalAdmission(c.ctx, c.order)
		if c.admit != (err == nil) || (err != nil && !errors.Is(err, store.ErrCompanionClaimRefused)) {
			t.Fatalf("%s: err=%v", c.name, err)
		}
	}
}

// TestCompanionOrdersCommittedHook proves the release hook seam: a service
// without a dispatcher or hooks does nothing, and with hooks it forwards the
// released order.
func TestCompanionOrdersCommittedHook(t *testing.T) {
	(&Service{}).companionOrdersCommitted(t.Context(), "t-1", []string{"o-1"}, "attempt-1")
	(&Service{Dispatcher: &dispatch.Dispatcher{}}).companionOrdersCommitted(t.Context(), "t-1", []string{"o-1"}, "attempt-1")
	st, opCtx, issued, _ := companionAdmissionFixture(t)
	if _, err := st.UpdateCompanionConnection(opCtx, "alpha", issued.ID, store.CompanionConnectionUpdate{SubscribedEventTypes: &[]string{store.CompanionEventWorkOrderClaimable}}); err != nil {
		t.Fatal(err)
	}
	hooks := &companions.Hooks{Emitter: &companions.Emitter{Store: st}, Store: st}
	service := &Service{Store: st, Dispatcher: &dispatch.Dispatcher{Companions: hooks}}
	// No such task exists, so the hook reads nothing claimable and records
	// nothing; the call returns without error or panic.
	service.companionOrdersCommitted(opCtx, "t-missing", []string{"o-missing"}, "attempt-1")
	page, err := st.ListCompanionEvents(opCtx, "alpha", issued.ID, "", 10)
	if err != nil || len(page.Events) != 0 {
		t.Fatalf("events = %+v err=%v", page.Events, err)
	}
	// A claimable order is forwarded through the seam: the subscribed
	// Companion receives exactly its work_order.claimable event.
	task := core.Task{ID: "t-released", Workspace: "alpha", Repo: "app", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(opCtx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(opCtx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(opCtx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage}); err != nil {
		t.Fatal(err)
	}
	service.companionOrdersCommitted(opCtx, task.ID, []string{job.ID}, "attempt-1")
	page, err = st.ListCompanionEvents(opCtx, "alpha", issued.ID, "", 10)
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("events after a claimable release = %+v err=%v", page.Events, err)
	}
	event := page.Events[0]
	if event.EventType != store.CompanionEventWorkOrderClaimable || event.EventID != companions.ClaimableEventID(job.ID, "attempt-1") || event.Payload.WorkOrderID != job.ID || event.Payload.TaskID != task.ID {
		t.Fatalf("forwarded event = %+v", event)
	}
}

// admissionFailingStore fails the named Companion read of claim admission.
type admissionFailingStore struct {
	store.Backend
	fail string
}

var errAdmissionRead = errors.New("admission read failed")

func (s *admissionFailingStore) GetCompanionConnection(ctx context.Context, workspaceID, companionID string) (store.CompanionConnection, error) {
	if s.fail == "connection" {
		return store.CompanionConnection{}, errAdmissionRead
	}
	return s.Backend.GetCompanionConnection(ctx, workspaceID, companionID)
}

func (s *admissionFailingStore) GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (store.CompanionAgent, error) {
	if s.fail == "agent" {
		return store.CompanionAgent{}, errAdmissionRead
	}
	return s.Backend.GetCompanionAgent(ctx, workspaceID, companionID, handle)
}

// TestCompanionClaimAdmissionReadErrors injects a backend error into each
// read of claim admission: the error is returned, not a refusal, and the
// claim is not admitted.
func TestCompanionClaimAdmissionReadErrors(t *testing.T) {
	st, opCtx, issued, operator := companionAdmissionFixture(t)
	order := core.WorkOrder{ID: "o-1", TaskID: "t-1", Stage: core.StageImplement}
	task := core.Task{ID: "t-1", Workspace: "alpha"}
	for fail, handle := range map[string]string{"connection": "", "agent": "builder"} {
		ctx := store.WithActor(opCtx, core.CompanionActor(issued.ID, operator, handle))
		claim := core.WorkOrderClaim{}
		err := companionClaimAdmission(ctx, &admissionFailingStore{Backend: st, fail: fail}, &claim, order, task)
		if !errors.Is(err, errAdmissionRead) || errors.Is(err, store.ErrCompanionClaimRefused) {
			t.Fatalf("a failed %s read err=%v", fail, err)
		}
	}
}

// submittedView serves one order as submitted, so a test can read the
// submitted-order observation path without the submission flow.
type submittedView struct {
	store.Backend
	id string
}

func (s submittedView) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := s.Backend.GetWorkOrder(ctx, id)
	if err == nil && id == s.id {
		order.State = core.WorkOrderSubmitted
	}
	return order, err
}

// TestGetBindsTheObservedClaimToItsCaller proves that get_work_order's
// service read judges the caller against the order it builds the contract
// from (component-mcp-protocol v48 invariant 8). After the claim is
// replaced by another connection of the same owner with the same session,
// the first connection gets no contract and renews nothing. A submitted
// order is observable only by the connection that holds it.
func TestGetBindsTheObservedClaimToItsCaller(t *testing.T) {
	st, opCtx, first, operator := companionAdmissionFixture(t)
	second, err := st.CreateCompanionConnection(opCtx, "alpha", store.CompanionConnectionInput{Name: "Second", OwnerUserID: operator, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	if err != nil {
		t.Fatal(err)
	}
	firstCtx := store.WithActor(opCtx, core.CompanionActor(first.ID, operator, ""))
	secondCtx := store.WithActor(opCtx, core.CompanionActor(second.ID, operator, ""))
	system := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "app", Title: "Bound", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	if err := st.CreateTask(system, task); err != nil {
		t.Fatal(err)
	}
	jobID := task.ID + "-implement-1"
	if err := st.CreateJob(system, core.Job{ID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	adapter := storetest.For(st)
	if err := adapter.CreateWorkOrder(system, core.WorkOrder{ID: jobID, JobID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	claim := func(connection store.IssuedCompanionConnection) core.WorkOrder {
		t.Helper()
		order, err := adapter.ClaimWorkOrder(system, jobID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(operator), OwnerUserID: operator, CompanionID: connection.ID,
			SessionID: "shared-session", ClientToken: "shared-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return order
	}
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: st, Pack: p}

	claimed := claim(first)
	if _, err := service.Get(firstCtx, jobID, "shared-session"); err != nil {
		t.Fatalf("the holding connection's read: %v", err)
	}
	// The first claim is released and the order is claimed again by the
	// second connection with the same owner and session.
	if _, err := storetest.ReleaseWorkerClaim(firstCtx, st, jobID, "", core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.RecoverWorkOrder(system, st, jobID, "recover-bound", time.Hour); err != nil {
		t.Fatal(err)
	}
	replacement := claim(second)
	if _, err := service.Get(firstCtx, jobID, "shared-session"); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("the first connection's read of the replacement: err=%v, want ErrWorkOrderClaimUnauthorized", err)
	}
	if _, err := service.Get(opCtx, jobID, "shared-session"); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("the owner's read of the replacement: err=%v, want ErrWorkOrderClaimUnauthorized", err)
	}
	after, err := st.GetWorkOrder(system, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CompanionID != second.ID || !after.LeaseExpiresAt.Equal(replacement.LeaseExpiresAt) || after.AttemptID != replacement.AttemptID {
		t.Fatalf("a refused read renewed or changed the replacement: before=%v after=%v companion=%q", replacement.LeaseExpiresAt, after.LeaseExpiresAt, after.CompanionID)
	}

	// A submitted order is observable only by the connection that holds it.
	submitted := &Service{Store: submittedView{Backend: st, id: jobID}, Pack: p}
	if _, err := submitted.ObservableOrder(secondCtx, jobID, "shared-session"); err != nil {
		t.Fatalf("the holding connection's observation of its submitted order: %v", err)
	}
	for name, ctx := range map[string]context.Context{"another connection": firstCtx, "the owner": opCtx} {
		if _, err := submitted.ObservableOrder(ctx, jobID, "shared-session"); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
			t.Fatalf("%s observing a submitted Companion order: err=%v", name, err)
		}
	}
}

// pauseAfterAdmission runs pause once, right before the service's first
// order update or transcript artifact write, which is after the service has
// admitted the caller and before the store write that the caller check
// guards.
type pauseAfterAdmission struct {
	store.Backend
	once  sync.Once
	pause func()
}

func (s *pauseAfterAdmission) UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	s.once.Do(s.pause)
	return s.Backend.UpdateWorkOrderCommand(ctx, lease, order, commands...)
}

func (s *pauseAfterAdmission) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	s.once.Do(s.pause)
	return s.Backend.ReportWorkOrderCommand(ctx, lease, report)
}

func (s *pauseAfterAdmission) CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	s.once.Do(s.pause)
	return s.Backend.CreateArtifact(ctx, artifact, content)
}

// TestLateClaimCallsKeepTheReplacementClaim proves that a progress report, a
// usage report, and a transcript upload admitted for one connection's claim
// fail when that claim is released, recovered, and reclaimed by another
// connection of the same owner under the same session before the store
// write (component-mcp-protocol v48 invariant 8). The replacement claim
// keeps its attribution, attempt, lease, progress, usage, and transcript,
// and the refused upload records no self-reported event. The live holder
// and a person on their own claim still report and upload.
func TestLateClaimCallsKeepTheReplacementClaim(t *testing.T) {
	st, opCtx, first, operator := companionAdmissionFixture(t)
	second, err := st.CreateCompanionConnection(opCtx, "alpha", store.CompanionConnectionInput{Name: "Second", OwnerUserID: operator, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	if err != nil {
		t.Fatal(err)
	}
	firstCtx := store.WithActor(opCtx, core.CompanionActor(first.ID, operator, ""))
	secondCtx := store.WithActor(opCtx, core.CompanionActor(second.ID, operator, ""))
	system := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	adapter := storetest.For(st)
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	tokens := 0
	newOrder := func(t *testing.T) (core.Task, string) {
		t.Helper()
		task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "app", Title: "Late", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		task.Branch = "conveyor/task-" + task.ID
		if err := st.CreateTask(system, task); err != nil {
			t.Fatal(err)
		}
		jobID := task.ID + "-implement-1"
		if err := st.CreateJob(system, core.Job{ID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := adapter.CreateWorkOrder(system, core.WorkOrder{ID: jobID, JobID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
			t.Fatal(err)
		}
		return task, jobID
	}
	claim := func(t *testing.T, jobID, companionID string) core.WorkOrder {
		t.Helper()
		tokens++
		order, err := adapter.ClaimWorkOrder(system, jobID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(operator), OwnerUserID: operator, CompanionID: companionID,
			SessionID: "shared-session", ClientToken: fmt.Sprintf("late-token-%d", tokens), Lease: time.Hour, ExecutionTimeout: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return order
	}
	selfReported := func(t *testing.T, taskID string) int {
		t.Helper()
		events, err := st.ListEvents(system, taskID)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Kind == "transcript.self_reported" {
				count++
			}
		}
		return count
	}
	calls := map[string]func(*Service, context.Context, string) error{
		"progress": func(s *Service, ctx context.Context, id string) error {
			_, err := s.Progress(ctx, id, "shared-session", "late progress")
			return err
		},
		"usage": func(s *Service, ctx context.Context, id string) error {
			_, err := s.Usage(ctx, id, "shared-session", 911, 922)
			return err
		},
		"transcript": func(s *Service, ctx context.Context, id string) error {
			_, err := s.UploadTranscript(ctx, id, "shared-session", "late transcript")
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			task, jobID := newOrder(t)
			admitted := claim(t, jobID, first.ID)
			var replacement core.WorkOrder
			kept := core.Transcript{JobID: jobID, URI: "artifact://replacement", RedactionStats: core.RedactionStats{Exact: 3}, CreatedAt: time.Now().UTC()}
			paused := &pauseAfterAdmission{Backend: st, pause: func() {
				if _, err := storetest.ReleaseWorkerClaim(firstCtx, st, jobID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
					t.Error(err)
					return
				}
				if _, err := storetest.RecoverWorkOrder(system, st, jobID, "recover-"+jobID, time.Hour); err != nil {
					t.Error(err)
					return
				}
				replacement = claim(t, jobID, second.ID)
				holder := store.WithClaimBinding(secondCtx, store.ClaimBinding{WorkOrderID: jobID, SessionID: replacement.SessionID, ClaimantID: replacement.ClaimantID})
				if err := st.UpsertTranscript(holder, kept); err != nil {
					t.Error(err)
				}
			}}
			late := &Service{Store: paused, Pack: p}
			artifactsBefore, err := st.ListArtifacts(system)
			if err != nil {
				t.Fatal(err)
			}
			if err := call(late, firstCtx, jobID); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
				t.Fatalf("the late %s: err=%v, want ErrWorkOrderClaimUnauthorized", name, err)
			}
			// The refused call stored no artifact: neither the late
			// transcript's content nor any other.
			if lateSum := sha256.Sum256([]byte("late transcript")); name == "transcript" {
				if _, _, err := st.GetArtifact(system, fmt.Sprintf("%x", lateSum)); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("the late %s: artifact lookup err=%v, want ErrNotFound", name, err)
				}
			}
			if artifactsAfter, err := st.ListArtifacts(system); err != nil || len(artifactsAfter) != len(artifactsBefore) {
				t.Fatalf("the late %s stored artifacts: before=%d after=%d err=%v", name, len(artifactsBefore), len(artifactsAfter), err)
			}
			after, err := st.GetWorkOrder(system, jobID)
			if err != nil {
				t.Fatal(err)
			}
			if after.State != core.WorkOrderClaimed || after.CompanionID != second.ID || after.AttemptID != replacement.AttemptID || !after.LeaseExpiresAt.Equal(replacement.LeaseExpiresAt) ||
				after.Progress != replacement.Progress || after.TokensIn != replacement.TokensIn || after.TokensOut != replacement.TokensOut || after.UsageReported != replacement.UsageReported {
				t.Fatalf("the late %s changed the replacement:\nbefore=%+v\nafter=%+v", name, replacement, after)
			}
			transcript, err := st.GetTranscript(system, jobID)
			if err != nil || transcript.URI != kept.URI || transcript.RedactionStats != kept.RedactionStats {
				t.Fatalf("the late %s replaced the transcript: %+v err=%v", name, transcript, err)
			}
			if count := selfReported(t, task.ID); count != 0 {
				t.Fatalf("the late %s recorded %d self-reported transcript events", name, count)
			}

			// The live holder keeps the act on its claim.
			service := &Service{Store: st, Pack: p}
			if err := call(service, secondCtx, jobID); err != nil {
				t.Fatalf("the live holder's %s: %v", name, err)
			}
			// A person keeps the act on their own claim.
			_, own := newOrder(t)
			claim(t, own, "")
			if err := call(service, opCtx, own); err != nil {
				t.Fatalf("a person's %s on their own claim: %v", name, err)
			}
		})
	}
}

// pauseBeforeTaskLock runs pause once, right before the service takes the
// task side-effect lock: after submit_for_review's first admission and
// before its admission and replay inside the lock.
type pauseBeforeTaskLock struct {
	store.Backend
	once  sync.Once
	pause func()
}

func (s *pauseBeforeTaskLock) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	s.once.Do(s.pause)
	return s.Backend.WithTaskSideEffectLock(ctx, taskID, fn)
}

// lateSubmissionFixture is a claimed implement order on a Companion
// fixture with a submission-capable service.
type lateSubmissionFixture struct {
	st             store.Backend
	opCtx          context.Context
	system         context.Context
	first, second  store.IssuedCompanionConnection
	operator       string
	cfg            *config.Config
	jobID, session string
}

func newLateSubmissionFixture(t *testing.T) *lateSubmissionFixture {
	t.Helper()
	st, opCtx, first, operator := companionAdmissionFixture(t)
	second, err := st.CreateCompanionConnection(opCtx, "alpha", store.CompanionConnectionInput{Name: "Second", OwnerUserID: operator, Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
	if err != nil {
		t.Fatal(err)
	}
	f := &lateSubmissionFixture{st: st, opCtx: opCtx, system: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha"), first: first, second: second, operator: operator, session: "shared-session"}
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "app", Title: "Late submission", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	if err := st.CreateTask(f.system, task); err != nil {
		t.Fatal(err)
	}
	f.jobID = task.ID + "-implement-1"
	if err := st.CreateJob(f.system, core.Job{ID: f.jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(f.system, core.WorkOrder{ID: f.jobID, JobID: f.jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	f.cfg = &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Hour}}}}
	return f
}

func (f *lateSubmissionFixture) actor(connection store.IssuedCompanionConnection) context.Context {
	return store.WithActor(f.opCtx, core.CompanionActor(connection.ID, f.operator, ""))
}

func (f *lateSubmissionFixture) claim(t *testing.T, companionID, token string) core.WorkOrder {
	t.Helper()
	order, err := storetest.For(f.st).ClaimWorkOrder(f.system, f.jobID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(f.operator), OwnerUserID: f.operator, CompanionID: companionID,
		SessionID: f.session, ClientToken: token, Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return order
}

func (f *lateSubmissionFixture) service(st store.Backend) *Service {
	dispatcher := dispatch.New(f.st, f.cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	service := &Service{Store: st, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return f.cfg, nil },
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/change.go"}, nil
		}}
	prepareSubmissionTest(service)
	return service
}

func (f *lateSubmissionFixture) events(t *testing.T) int {
	t.Helper()
	order, err := f.st.GetWorkOrder(f.system, f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.st.ListEvents(f.system, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

// TestLateSubmissionReplayAnswersOnlyItsHolder proves the fourth review's
// fix (component-mcp-protocol v48 invariant 8): a submit_for_review admitted
// for one connection pauses before the task lock while another connection
// of the same owner reclaims the order under the same session and submits
// the same head. The paused caller is refused with neither receipt nor
// governance data, a person and the first connection are refused on replay
// too, and the matching caller replays the recorded result with no new
// writes.
func TestLateSubmissionReplayAnswersOnlyItsHolder(t *testing.T) {
	f := newLateSubmissionFixture(t)
	firstCtx, secondCtx := f.actor(f.first), f.actor(f.second)
	plain := f.service(f.st)
	head := submissionTestHead(plain)
	admitted := f.claim(t, f.first.ID, "first-token")
	var replacement map[string]any
	paused := &pauseBeforeTaskLock{Backend: f.st, pause: func() {
		if _, err := storetest.ReleaseWorkerClaim(firstCtx, f.st, f.jobID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
			t.Error(err)
			return
		}
		if _, err := storetest.RecoverWorkOrder(f.system, f.st, f.jobID, "recover-"+f.jobID, time.Hour); err != nil {
			t.Error(err)
			return
		}
		f.claim(t, f.second.ID, "second-token")
		var err error
		if replacement, err = plain.SubmitForReviewWithReviewSeats(secondCtx, f.jobID, f.session, head, nil, nil); err != nil {
			t.Errorf("the replacement's submission: %v", err)
		}
	}}
	late := f.service(paused)
	result, err := late.SubmitForReviewWithReviewSeats(firstCtx, f.jobID, f.session, head, nil, nil)
	if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("the paused caller: result=%v err=%v, want no receipt and ErrWorkOrderClaimUnauthorized", result, err)
	}
	if replacement == nil {
		t.Fatal("the replacement recorded no submission")
	}
	before := f.events(t)
	for name, ctx := range map[string]context.Context{"the first connection": firstCtx, "the owning person": f.opCtx} {
		if result, err := plain.SubmitForReviewWithReviewSeats(ctx, f.jobID, f.session, head, nil, nil); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
			t.Fatalf("%s replaying the replacement's submission: result=%v err=%v", name, result, err)
		}
	}
	replay, err := plain.SubmitForReviewWithReviewSeats(secondCtx, f.jobID, f.session, head, nil, nil)
	if err != nil || replay["replayed"] != true {
		t.Fatalf("the matching caller's replay = %v err=%v", replay, err)
	}
	if after := f.events(t); after != before {
		t.Fatalf("refused calls and the replay wrote %d events", after-before)
	}
}

// swapHolderView serves the order to the first reads unchanged and, from
// read swapAfter on, as reclaimed by another connection with a new attempt.
type swapHolderView struct {
	store.Backend
	id          string
	companionID string
	// claimantID, when set, is the replacement claim's run:<owner>.
	claimantID string
	mu         sync.Mutex
	reads      int
	swapAfter  int
}

func (s *swapHolderView) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := s.Backend.GetWorkOrder(ctx, id)
	if err != nil || id != s.id {
		return order, err
	}
	s.mu.Lock()
	s.reads++
	swapped := s.reads > s.swapAfter
	s.mu.Unlock()
	if swapped {
		order.CompanionID, order.AttemptID = s.companionID, "attempt-replacement"
		if s.claimantID != "" {
			order.ClaimantID = s.claimantID
		}
	}
	return order, nil
}

// claimAs claims the fixture order for a person: owner's run:<owner>
// claimant and no Companion attribution.
func (f *lateSubmissionFixture) claimAs(t *testing.T, owner, token string) core.WorkOrder {
	t.Helper()
	order, err := storetest.For(f.st).ClaimWorkOrder(f.system, f.jobID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), OwnerUserID: owner,
		SessionID: f.session, ClientToken: token, Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return order
}

// person is the context of a person's MCP call: the person actor, their
// credential, and their credential-derived run:<owner> claimant.
func (f *lateSubmissionFixture) person(owner string) context.Context {
	ctx := store.WithCredential(store.WithActor(f.system, store.Actor{ID: store.UserActorID(owner), Role: core.ActorUser}),
		core.AuthenticatedCredential{ID: "credential-" + owner, OwnerUserID: owner, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	return WithCallerClaimant(ctx, core.TaskRunClaimantID(owner))
}

// otherOwner is a second person's user ID for the two-owner cases.
const otherOwner = "usr_second_owner_fixture"

// TestAwaitReviewAnswersOnlyTheCurrentPersonalClaimant proves that
// await_review compares each fresh row's claimant with the caller's
// credential-derived run:<owner> (component-mcp-protocol v48 invariant 8):
// when another person's claim under the same session replaces the caller's
// during the wait, the caller gets neither the review result nor the pending
// progress, and the replacement's own owner gets both.
func TestAwaitReviewAnswersOnlyTheCurrentPersonalClaimant(t *testing.T) {
	f := newLateSubmissionFixture(t)
	first, second := f.person(f.operator), f.person(otherOwner)
	order := f.claimAs(t, f.operator, "personal-await-token")
	view := func(swapAfter int) *Service {
		return &Service{Store: &swapHolderView{Backend: f.st, id: f.jobID, claimantID: core.TaskRunClaimantID(otherOwner), swapAfter: swapAfter}}
	}
	// Timeout: no result, so the answer is the pending progress.
	if result, err := view(1).AwaitReview(first, f.jobID, f.session, 50*time.Millisecond); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("pending progress after another person's claim: result=%v err=%v", result, err)
	}
	if result, err := view(0).AwaitReview(second, f.jobID, f.session, 50*time.Millisecond); err != nil || result["status"] != "pending" {
		t.Fatalf("the replacement owner's pending progress = %v err=%v", result, err)
	}
	// Result notice.
	if err := f.st.AppendEvent(f.system, core.Event{TaskID: order.TaskID, Kind: "review.completed", Payload: core.JSONPayload(map[string]any{"verdict": "approve"})}); err != nil {
		t.Fatal(err)
	}
	if result, err := view(1).AwaitReview(first, f.jobID, f.session, time.Second); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("a review result after another person's claim: result=%v err=%v", result, err)
	}
	if result, err := view(0).AwaitReview(second, f.jobID, f.session, time.Second); err != nil || result["verdict"] != "approve" {
		t.Fatalf("the replacement owner's review result = %v err=%v", result, err)
	}
	// The unchanged holder, and another person who names no claimant (an
	// unbound call), keep their answers.
	if result, err := (&Service{Store: f.st}).AwaitReview(first, f.jobID, f.session, time.Second); err != nil || result["verdict"] != "approve" {
		t.Fatalf("the unchanged holder's review result = %v err=%v", result, err)
	}
}

// TestAwaitReviewTimeoutChecksTheReplacementAnswer proves that, at timeout,
// an answer read for a new attempt of the same holder is judged again before
// it leaves: if another connection takes the order during that read, the
// caller is refused.
func TestAwaitReviewTimeoutChecksTheReplacementAnswer(t *testing.T) {
	f := newLateSubmissionFixture(t)
	firstCtx := f.actor(f.first)
	f.claim(t, f.first.ID, "timeout-replacement-token")
	view := &stagedHolderView{Backend: f.st, id: f.jobID, stages: []func(*core.WorkOrder){
		nil, // the first read admits the caller
		func(o *core.WorkOrder) { o.AttemptID = "attempt-same-holder" },
		func(o *core.WorkOrder) { o.AttemptID, o.CompanionID = "attempt-other-connection", f.second.ID },
	}}
	if result, err := (&Service{Store: view}).AwaitReview(firstCtx, f.jobID, f.session, 50*time.Millisecond); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("a replacement answer read while another connection took the order: result=%v err=%v", result, err)
	}
}

// stagedHolderView serves the order's reads through stages, one per read;
// the last stage holds for every later read.
type stagedHolderView struct {
	store.Backend
	id     string
	mu     sync.Mutex
	reads  int
	stages []func(*core.WorkOrder)
}

func (s *stagedHolderView) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := s.Backend.GetWorkOrder(ctx, id)
	if err != nil || id != s.id {
		return order, err
	}
	s.mu.Lock()
	stage := s.stages[min(s.reads, len(s.stages)-1)]
	s.reads++
	s.mu.Unlock()
	if stage != nil {
		stage(&order)
	}
	return order, nil
}

// TestLateSubmissionReplayAcrossPersonalClaimants proves the submitted-order
// replay compares the row's claimant with the caller's: another person's
// claim under the same session submits the same head while a person's call
// waits before the task lock, and the waiting person gets no receipt; the
// replacement's owner replays its recorded result with no new writes.
func TestLateSubmissionReplayAcrossPersonalClaimants(t *testing.T) {
	f := newLateSubmissionFixture(t)
	first, second := f.person(f.operator), f.person(otherOwner)
	plain := f.service(f.st)
	head := submissionTestHead(plain)
	admitted := f.claimAs(t, f.operator, "personal-first-token")
	var replacement map[string]any
	paused := &pauseBeforeTaskLock{Backend: f.st, pause: func() {
		if _, err := storetest.ReleaseWorkerClaim(f.system, f.st, f.jobID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
			t.Error(err)
			return
		}
		if _, err := storetest.RecoverWorkOrder(f.system, f.st, f.jobID, "recover-personal-"+f.jobID, time.Hour); err != nil {
			t.Error(err)
			return
		}
		f.claimAs(t, otherOwner, "personal-second-token")
		var err error
		if replacement, err = plain.SubmitForReviewWithReviewSeats(second, f.jobID, f.session, head, nil, nil); err != nil {
			t.Errorf("the replacement's submission: %v", err)
		}
	}}
	result, err := f.service(paused).SubmitForReviewWithReviewSeats(first, f.jobID, f.session, head, nil, nil)
	if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("the waiting person: result=%v err=%v, want no receipt and ErrWorkOrderClaimUnauthorized", result, err)
	}
	if replacement == nil {
		t.Fatal("the replacement recorded no submission")
	}
	before := f.events(t)
	if result, err := plain.SubmitForReviewWithReviewSeats(first, f.jobID, f.session, head, nil, nil); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("the first person replaying: result=%v err=%v", result, err)
	}
	replay, err := plain.SubmitForReviewWithReviewSeats(second, f.jobID, f.session, head, nil, nil)
	if err != nil || replay["replayed"] != true {
		t.Fatalf("the replacement owner's replay = %v err=%v", replay, err)
	}
	if after := f.events(t); after != before {
		t.Fatalf("refused calls and the replay wrote %d events", after-before)
	}
}

// TestOwnClaimReadsCompareTheCallersClaimant proves that every own-claim
// Service path through claimBoundOrder refuses a person whose session
// matches but whose credential-derived run:<owner> is not the order's
// claimant, while get_work_order keeps its observation rule and the
// claimant's own owner keeps the act (component-mcp-protocol v48 invariant
// 8).
func TestOwnClaimReadsCompareTheCallersClaimant(t *testing.T) {
	f := newLateSubmissionFixture(t)
	first, second := f.person(f.operator), f.person(otherOwner)
	f.claimAs(t, otherOwner, "own-claim-token")
	p, err := pack.Load("")
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{Store: f.st, Pack: p}
	for name, call := range map[string]func(context.Context) error{
		"report_progress": func(ctx context.Context) error {
			_, err := service.Progress(ctx, f.jobID, f.session, "own")
			return err
		},
		"report_usage": func(ctx context.Context) error { _, err := service.Usage(ctx, f.jobID, f.session, 1, 2); return err },
		"upload_transcript": func(ctx context.Context) error {
			_, err := service.UploadTranscript(ctx, f.jobID, f.session, "own transcript")
			return err
		},
		"upload_implementer_evidence": func(ctx context.Context) error {
			_, err := service.UploadImplementerEvidence(ctx, f.jobID, f.session, func() (ImplementerEvidenceUpload, error) {
				return ImplementerEvidenceUpload{UploadID: "own", Chunk: &store.ImplementerEvidenceChunk{Content: []byte("x"), ContentType: "image/png"}}, nil
			})
			return err
		},
		"read_artifact": func(ctx context.Context) error {
			_, err := service.ReadArtifact(ctx, f.jobID, f.session, "missing")
			return err
		},
		"refresh_work_order_context": func(ctx context.Context) error {
			_, err := service.RefreshContext(ctx, f.jobID, f.session, "")
			return err
		},
		"read_review_material": func(ctx context.Context) error {
			_, err := service.ReadReviewMaterial(ctx, f.jobID, f.session, ReviewMaterialRequest{Part: "diff"})
			return err
		},
		"submit_plan": func(ctx context.Context) error {
			_, err := service.SubmitPlan(ctx, f.jobID, f.session, pipeline.StructuredPlan{})
			return err
		},
		"submit_for_review preview": func(ctx context.Context) error {
			_, err := service.PreviewSubmissionGovernance(ctx, f.jobID, f.session, "head")
			return err
		},
		"submit_review_verdict": func(ctx context.Context) error {
			_, err := service.SubmitVerdict(ctx, f.jobID, f.session, pipeline.Review{})
			return err
		},
		"await_review": func(ctx context.Context) error {
			_, err := service.AwaitReview(ctx, f.jobID, f.session, time.Millisecond)
			return err
		},
	} {
		if err := call(first); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
			t.Errorf("%s by another person with the same session: err=%v, want ErrWorkOrderClaimUnauthorized", name, err)
		}
	}
	// The claimant's own owner keeps the acts.
	if _, err := service.Progress(second, f.jobID, f.session, "own progress"); err != nil {
		t.Fatalf("the claimant's own progress: %v", err)
	}
	if _, err := service.UploadTranscript(second, f.jobID, f.session, "own transcript"); err != nil {
		t.Fatalf("the claimant's own transcript: %v", err)
	}
	// get_work_order keeps the observation rule: the session on a claimed
	// order, and the claim attribution, not the claimant.
	if _, err := service.Get(first, f.jobID, f.session); err != nil {
		t.Fatalf("get_work_order under the observation rule: %v", err)
	}
}

// TestAwaitReviewAnswersOnlyTheCurrentHolder proves that await_review judges
// the caller again before it answers (component-mcp-protocol v48 invariant
// 8): when the holder changes during the wait, the earlier caller gets
// neither the review result nor the pending seat progress, and the matching
// caller gets both.
func TestAwaitReviewAnswersOnlyTheCurrentHolder(t *testing.T) {
	f := newLateSubmissionFixture(t)
	firstCtx, secondCtx := f.actor(f.first), f.actor(f.second)
	order := f.claim(t, f.first.ID, "await-token")
	view := func(swapAfter int) *Service {
		return &Service{Store: &swapHolderView{Backend: f.st, id: f.jobID, companionID: f.second.ID, swapAfter: swapAfter}}
	}
	// Timeout: no result, so the answer is the pending progress.
	if result, err := view(1).AwaitReview(firstCtx, f.jobID, f.session, 50*time.Millisecond); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("pending progress after a holder change: result=%v err=%v", result, err)
	}
	if result, err := view(0).AwaitReview(secondCtx, f.jobID, f.session, 50*time.Millisecond); err != nil || result["status"] != "pending" {
		t.Fatalf("the matching caller's pending progress = %v err=%v", result, err)
	}
	// Result notice: a review result is recorded after the claim.
	if err := f.st.AppendEvent(f.system, core.Event{TaskID: order.TaskID, Kind: "review.completed", Payload: core.JSONPayload(map[string]any{"verdict": "approve"})}); err != nil {
		t.Fatal(err)
	}
	if result, err := view(1).AwaitReview(firstCtx, f.jobID, f.session, time.Second); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) || result != nil {
		t.Fatalf("a review result after a holder change: result=%v err=%v", result, err)
	}
	if result, err := view(0).AwaitReview(secondCtx, f.jobID, f.session, time.Second); err != nil || result["verdict"] != "approve" {
		t.Fatalf("the matching caller's review result = %v err=%v", result, err)
	}
	// The unchanged holder still receives the result.
	if result, err := (&Service{Store: f.st}).AwaitReview(firstCtx, f.jobID, f.session, time.Second); err != nil || result["verdict"] != "approve" {
		t.Fatalf("the unchanged holder's review result = %v err=%v", result, err)
	}
}

// failingTaskView fails every task lookup with err.
type failingTaskView struct {
	store.Backend
	err error
}

func (s failingTaskView) GetTask(context.Context, string) (core.Task, error) {
	return core.Task{}, s.err
}

// TestUploadTranscriptReturnsTaskLookupFailure proves that a task lookup
// failure reaches the claim holder as it is, not as a claim refusal, and
// that the upload stores nothing.
func TestUploadTranscriptReturnsTaskLookupFailure(t *testing.T) {
	f := newLateSubmissionFixture(t)
	f.claimAs(t, f.operator, "lookup-failure-token")
	lookup := errors.New("task lookup failed")
	before, err := f.st.ListArtifacts(f.system)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&Service{Store: failingTaskView{Backend: f.st, err: lookup}}).UploadTranscript(f.person(f.operator), f.jobID, f.session, "holder transcript")
	if !errors.Is(err, lookup) || errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("upload with a failing task lookup: err=%v, want the lookup failure", err)
	}
	if after, err := f.st.ListArtifacts(f.system); err != nil || len(after) != len(before) {
		t.Fatalf("the failed upload stored artifacts: before=%d after=%d err=%v", len(before), len(after), err)
	}
	if transcript, err := f.st.GetTranscript(f.system, f.jobID); err == nil {
		t.Fatalf("the failed upload stored a transcript pointer: %+v", transcript)
	}
}

// pauseAfterVerdictRefresh runs pause once, right after submit_review_verdict
// records its context refresh: after the verdict's admission and before its
// decision reaches the store.
type pauseAfterVerdictRefresh struct {
	store.Backend
	once  sync.Once
	pause func()
}

func (s *pauseAfterVerdictRefresh) RecordInProcessContextObservation(ctx context.Context, lease taskops.TaskLease, o core.ContextObservation) (core.ContextObservation, error) {
	return s.Backend.(store.ContextObservationStore).RecordInProcessContextObservation(ctx, lease, o)
}

func (s *pauseAfterVerdictRefresh) RecordContextObservation(ctx context.Context, lease taskops.TaskLease, o core.ContextObservation) (core.ContextObservation, error) {
	receipt, err := s.Backend.(store.ContextObservationStore).RecordContextObservation(ctx, lease, o)
	if o.Kind == "context.verdict_refresh_observed" {
		s.once.Do(s.pause)
	}
	return receipt, err
}

// TestLateVerdictAcrossPersonalClaimants proves the seventh review's fix
// (component-mcp-protocol v48 invariant 8): a person's submit_review_verdict
// is admitted and pauses after its context refresh, while the seat is
// released, recovered, and claimed by a different person under the same
// session. The paused verdict is refused and records no verdict, seat change,
// or aggregate; the current holder's verdict is then accepted.
func TestLateVerdictAcrossPersonalClaimants(t *testing.T) {
	f := newLateSubmissionFixture(t)
	first, second := f.person(f.operator), f.person(otherOwner)
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "app", Title: "Late verdict", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	if err := f.st.CreateTask(f.system, task); err != nil {
		t.Fatal(err)
	}
	f.jobID = task.ID + "-review-1-seat-1"
	if err := f.st.CreateJob(f.system, core.Job{ID: f.jobID, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(f.st).CreateWorkOrder(f.system, core.WorkOrder{ID: f.jobID, JobID: f.jobID, TaskID: task.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1}); err != nil {
		t.Fatal(err)
	}
	// A review seat is claimed with pinned served requirements and
	// governance, as the service claims it.
	claimSeat := func(t *testing.T, owner, token string) core.WorkOrder {
		t.Helper()
		order, err := storetest.For(f.st).ClaimWorkOrder(f.system, f.jobID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(owner), OwnerUserID: owner,
			SessionID: f.session, ClientToken: token, Lease: time.Hour, ExecutionTimeout: time.Hour,
			Requirements: []core.ServedRequirementContext{}, Governance: &core.GovernanceSnapshot{}})
		if err != nil {
			t.Fatal(err)
		}
		return order
	}
	admitted := claimSeat(t, f.operator, "verdict-first-token")
	designApplicable, decisionCitable := false, false
	review := pipeline.Review{
		Verdict: "approve", ReasonCode: "approved", Summary: "late verdict fixture",
		RequirementCitations: &core.RequirementCitationAssessment{CitedIDs: []string{}, UnknownIDs: []string{}, UnservedIDs: []string{}, Conflicts: []string{}},
		DoneCriteriaCoverage: &core.DoneCriteriaAssessment{Applicable: false, Summary: "no criteria", Satisfied: []string{}, Unsatisfied: []string{}, Unverified: []string{}, Conflicts: []string{}},
		GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &designApplicable, DecisionCitable: &decisionCitable, CitedIDs: []string{}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{}},
	}
	decisions := func(t *testing.T) int {
		t.Helper()
		events, err := f.st.ListEvents(f.system, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Kind == "review.completed" || event.Kind == "review.round_completed" {
				count++
			}
		}
		return count
	}
	var replacement core.WorkOrder
	paused := &pauseAfterVerdictRefresh{Backend: f.st, pause: func() {
		if _, err := storetest.ReleaseWorkerClaim(f.system, f.st, f.jobID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
			t.Error(err)
			return
		}
		if _, err := storetest.RecoverWorkOrder(f.system, f.st, f.jobID, "recover-verdict-"+f.jobID, time.Hour); err != nil {
			t.Error(err)
			return
		}
		replacement = claimSeat(t, otherOwner, "verdict-second-token")
	}}
	if _, err := f.service(paused).SubmitVerdict(first, f.jobID, f.session, review); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("the paused verdict: err=%v, want ErrWorkOrderClaimUnauthorized", err)
	}
	if replacement.ID == "" {
		t.Fatal("the seat was not reclaimed")
	}
	if count := decisions(t); count != 0 {
		t.Fatalf("the paused verdict recorded %d review results", count)
	}
	seat, err := f.st.GetWorkOrder(f.system, f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	if seat.State != core.WorkOrderClaimed || seat.ClaimantID != replacement.ClaimantID || seat.AttemptID != replacement.AttemptID || !seat.LeaseExpiresAt.Equal(replacement.LeaseExpiresAt) {
		t.Fatalf("the paused verdict changed the seat:\nwant=%+v\ngot=%+v", replacement, seat)
	}
	if _, err := f.service(f.st).SubmitVerdict(second, f.jobID, f.session, review); err != nil {
		t.Fatalf("the current holder's verdict: %v", err)
	}
	if count := decisions(t); count == 0 {
		t.Fatal("the current holder's verdict recorded no review result")
	}
}
