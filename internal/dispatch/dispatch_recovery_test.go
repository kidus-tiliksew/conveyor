package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsconfig"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// These tests stop one step of the dispatcher once and then try the same act
// again. A failed step must state its error and change nothing, and the next
// try must do what the first one was asked to do.

var errRecoveryRead = errors.New("recovery test: the store did not answer")

// recoveryFaults fails one store call once. The call is named by the
// dispatcher function that makes it, so a test hits the read it means and not
// one that happens to come first.
type recoveryFaults struct {
	mergeIdentityStore
	mu           sync.Mutex
	method       string
	caller       string
	failed       int
	reads        int
	readsBefore  int
	approvals    int
	policyWrites int
	// Each hook runs once, right after the call it names, to let another act
	// in between two steps of the act under test.
	afterPlanRead func()
	afterApproval func()
	// gateView names a task whose next dispatcher read still shows it at its
	// gate, as a read just before the other act would.
	gateView string
}

func (s *recoveryFaults) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.mergeIdentityStore.GetTask(ctx, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.gateView == id {
		s.gateView, task.State, task.GateKind = "", core.TaskAwaiting, core.GateKindPlanApproval
	}
	return task, err
}

func (s *recoveryFaults) runOnce(hook *func()) {
	s.mu.Lock()
	run := *hook
	*hook = nil
	s.mu.Unlock()
	if run != nil {
		run()
	}
}

func (s *recoveryFaults) GetLatestSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	spec, ok, err := s.mergeIdentityStore.GetLatestSpecVersion(ctx, taskID)
	if recoveryCaller() == "pendingSpecGate" {
		s.runOnce(&s.afterPlanRead)
	}
	return spec, ok, err
}

func (s *recoveryFaults) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	if err := s.fail("create children"); err != nil {
		return nil, false, err
	}
	return s.mergeIdentityStore.MaterializeApprovedSpecVersionAtGate(ctx, taskID, version)
}

func (s *recoveryFaults) arm(method, caller string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.method, s.caller, s.failed, s.reads, s.readsBefore = method, caller, 0, 0, 0
}

// recoveryPassThrough names helpers that hand a read to the function that
// acts on it.
var recoveryPassThrough = map[string]bool{
	"reviewedHeadFromEvents": true, "gateReviewedHead": true, "observedMergeExpectedHead": true,
	"taskOrders": true, "activeWorkOrder": true, "activeImplementationWorkOrder": true, "transitionPlan": true, "transitionPlanVersion": true, "transitionPlanVersionOutcome": true,
}

// recoveryCaller is the dispatcher function that made the store call.
func recoveryCaller() string {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if _, name, ok := strings.Cut(frame.Function, "internal/dispatch.(*"); ok {
			receiver, method, _ := strings.Cut(name, ").")
			method, _, _ = strings.Cut(method, ".")
			if receiver != "recoveryFaults" && !recoveryPassThrough[method] {
				return method
			}
		}
		if !more {
			return ""
		}
	}
}

// readsReviewedHead reports whether the event read is the one that looks for
// the reviewed commit.
func readsReviewedHead() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ").reviewedHeadFromEvents") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (s *recoveryFaults) fail(method string) error {
	caller := recoveryCaller()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.method == method && s.caller == caller {
		s.method, s.readsBefore = "", s.reads
		s.failed++
		return errRecoveryRead
	}
	s.reads++
	return nil
}

func (s *recoveryFaults) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	method := "events"
	if readsReviewedHead() {
		method = "reviewed head"
	}
	if err := s.fail(method); err != nil {
		return nil, err
	}
	return s.mergeIdentityStore.ListCompactEvents(ctx, taskID)
}

func (s *recoveryFaults) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	if err := s.fail("orders"); err != nil {
		return nil, err
	}
	return s.mergeIdentityStore.ListWorkOrdersForTasks(ctx, taskIDs)
}

func (s *recoveryFaults) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if command.Kind == core.TaskInterventionApproveSpec {
		if err := s.fail("leave plan gate"); err != nil {
			return core.Task{}, err
		}
	}
	return s.mergeIdentityStore.ApplyTaskCommand(ctx, lease, id, command)
}

func (s *recoveryFaults) ApproveSpecVersion(ctx context.Context, taskID string, version int) error {
	s.mu.Lock()
	s.approvals++
	s.mu.Unlock()
	err := s.mergeIdentityStore.ApproveSpecVersion(ctx, taskID, version)
	s.runOnce(&s.afterApproval)
	return err
}

func (s *recoveryFaults) ApproveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int) ([]core.Task, error) {
	s.mu.Lock()
	s.approvals++
	s.mu.Unlock()
	return s.mergeIdentityStore.ApproveSpecVersionAndMaterialize(ctx, taskID, version)
}

func (s *recoveryFaults) QueueReviewPolicyStatus(ctx context.Context, taskID, head, desired string) (core.ReviewPolicyStatus, bool, error) {
	s.mu.Lock()
	s.policyWrites++
	s.mu.Unlock()
	return s.mergeIdentityStore.QueueReviewPolicyStatus(ctx, taskID, head, desired)
}

func (s *recoveryFaults) requireFailedOnce(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != 1 {
		t.Fatalf("failed calls=%d, want the one named call to fail", s.failed)
	}
}

func recoveryOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// recoveryRecord is everything the store holds about the task, as one text.
func recoveryRecord(t *testing.T, st store.Store, ctx context.Context, id string) string {
	t.Helper()
	var record []any
	add := func(value any, err error) {
		t.Helper()
		recoveryOK(t, err)
		record = append(record, value)
	}
	task, err := st.GetTask(ctx, id)
	add(task, err)
	for version := 1; ; version++ {
		spec, ok, err := st.GetSpecVersion(ctx, id, version)
		recoveryOK(t, err)
		if !ok {
			break
		}
		record = append(record, spec)
	}
	approvals, err := st.ListTaskApprovals(ctx, id)
	add(approvals, err)
	interventions, err := st.ListInterventions(ctx, id)
	add(interventions, err)
	events, err := st.ListEvents(ctx, id)
	add(events, err)
	orders, err := st.ListTaskWorkOrders(ctx, id)
	add(orders, err)
	riskOrders, err := st.ListTaskRiskOrders(ctx, id)
	add(riskOrders, err)
	policy, err := st.ListReviewPolicyStatuses(ctx, id)
	add(policy, err)
	raw, err := json.Marshal(record)
	recoveryOK(t, err)
	return string(raw)
}

func recoveryTask(t *testing.T, st store.Store, ctx context.Context, id string) core.Task {
	t.Helper()
	task, err := st.GetTask(ctx, id)
	recoveryOK(t, err)
	return task
}

func recoveryCount(t *testing.T, st store.Store, ctx context.Context, id, kind string) int {
	t.Helper()
	count, err := st.CountEvents(ctx, id, kind)
	recoveryOK(t, err)
	return count
}

func recoveryDocs(state string, asked *[]string) func(context.Context, string, string) githubtrigger.DocumentationPolicyDiscovery {
	return func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		*asked = append(*asked, revision)
		found := githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: state}
		if state == "present" {
			found.Policy = &docsconfig.Config{SchemaVersion: 1, Docs: []docsconfig.Document{{Path: "docs/api.md", Governs: []string{"internal/**"}}}, Rule: docsconfig.Rule{NoneStatement: "docs: none"}}
		}
		return found
	}
}

// interruptedPlanApproval approves a plan whose move out of the plan gate
// fails, and checks that the approval stands and the task still waits there.
func interruptedPlanApproval(t *testing.T, id, reviewedHead string) (context.Context, *recoveryFaults, core.Task, core.SpecVersion, *Dispatcher) {
	t.Helper()
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	base := store.NewMemory()
	faults := &recoveryFaults{mergeIdentityStore: mergeIdentityStore{base}}
	task := core.Task{ID: id, Workspace: "test", Repo: "app", Source: "github:acme/app#19", BaseBranch: "main", Branch: "conveyor/" + id, PolicyVersion: 1,
		SpecApproval: true, MergeApproval: true, State: core.TaskRunning, NextStage: core.StageSpec, ReviewedHeadSHA: reviewedHead, CreatedAt: time.Now().UTC()}
	recoveryOK(t, base.CreateTask(ctx, task))
	if reviewedHead != "" {
		recoveryOK(t, base.AppendEvent(ctx, core.Event{TaskID: id, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 1, "verdict": "approve", "approved_head_sha": reviewedHead})}))
	}
	job := core.Job{ID: id + "-spec-1", TaskID: id, Stage: core.StageSpec, State: core.JobPending}
	recoveryOK(t, base.CreateJob(ctx, job))
	d := New(faults, issuePublishingConfig(), nil)
	d.DisableMemoryQueueForTest()
	_, err := d.ApplyExternalPlan(ctx, task, job, pipeline.StructuredPlan{Markdown: planReviewSeatsMarkdown, Decomposition: []pipeline.DecompositionItem{}}, "codex", "gpt")
	recoveryOK(t, err)

	faults.arm("leave plan gate", "approvePlanAtGate")
	err = d.HandleIntervention(ctx, recoveryTask(t, base, ctx, id), job, core.Intervention{TaskID: id, Action: core.InterventionApprove, ReasonCode: "approved"})
	var committed *InterventionCommittedError
	if !errors.Is(err, errRecoveryRead) || !errors.As(err, &committed) {
		t.Fatalf("first approve err=%v, want the failed move after a committed approval", err)
	}
	faults.requireFailedOnce(t)
	waiting := recoveryTask(t, base, ctx, id)
	spec, ok, err := base.GetLatestSpecVersion(ctx, id)
	recoveryOK(t, err)
	if !ok || !spec.Approved || spec.ApprovedAt.IsZero() || waiting.State != core.TaskAwaiting || waiting.GateKind != core.GateKindPlanApproval || waiting.PlanState != core.PlanCompleted {
		t.Fatalf("after the failed move plan approved=%t task=%s/%s plan %s, want an approved plan at its gate", spec.Approved, waiting.State, waiting.GateKind, waiting.PlanState)
	}
	return ctx, faults, waiting, spec, d
}

func TestPlanResume(t *testing.T) {
	approve := func(ctx context.Context, d *Dispatcher, task core.Task) error {
		return d.HandleIntervention(ctx, task, core.Job{ID: task.ID + "-spec-1", Stage: core.StageSpec}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
	}
	// The second approve finishes the plan approval. A commit left by a review
	// before the plan was made again must not turn it into a code approval.
	t.Run("approve", func(t *testing.T) {
		for name, reviewed := range map[string]string{"first plan": "", "planned again after a review": "old-head"} {
			t.Run(name, func(t *testing.T) {
				ctx, faults, waiting, _, d := interruptedPlanApproval(t, "plan-resume-approve", reviewed)
				if err := approve(ctx, d, waiting); err != nil {
					t.Fatalf("second approve err=%v, want the task to go to implementation", err)
				}
				current := recoveryTask(t, faults.Store, ctx, waiting.ID)
				if current.State != core.TaskQueued || current.NextStage != core.StageImplement || current.GateKind != "" || current.PlanState != core.PlanCompleted {
					t.Fatalf("after the second approve task=%s next %s gate %q plan %s, want queued for implementation", current.State, current.NextStage, current.GateKind, current.PlanState)
				}
				if current.ApprovedHeadSHA != "" || recoveryCount(t, faults.Store, ctx, waiting.ID, "approval.bound") != 0 {
					t.Fatalf("the plan approval approved code at %q", current.ApprovedHeadSHA)
				}
				if command := lastStateCommand(t, faults.Store, ctx, waiting.ID); command != core.TaskInterventionApproveSpec {
					t.Fatalf("state command=%s", command)
				}
			})
		}
	})
	t.Run("once", func(t *testing.T) {
		ctx, faults, waiting, spec, d := interruptedPlanApproval(t, "plan-resume-once", "")
		if _, queued, err := faults.GetGitHubLifecycle(ctx, waiting.ID); err != nil || queued {
			t.Fatalf("issue follow-up before the move queued=%t err=%v", queued, err)
		}
		recoveryOK(t, approve(ctx, d, waiting))
		after, _, err := faults.GetLatestSpecVersion(ctx, waiting.ID)
		recoveryOK(t, err)
		if events := recoveryCount(t, faults.Store, ctx, waiting.ID, "spec.version_approved"); events != 1 || !after.ApprovedAt.Equal(spec.ApprovedAt) || faults.approvals != 1 {
			t.Fatalf("approval events=%d writes=%d time %s then %s, want the first approval only", events, faults.approvals, spec.ApprovedAt, after.ApprovedAt)
		}
		lifecycle, queued, err := faults.GetGitHubLifecycle(ctx, waiting.ID)
		if err != nil || !queued || lifecycle.SpecVersion != spec.Version || lifecycle.SourceIssueNumber != 19 {
			t.Fatalf("issue follow-up=%+v queued=%t err=%v", lifecycle, queued, err)
		}
		// The gate is left for good, so one more approve finds no plan gate.
		before := recoveryRecord(t, faults.Store, ctx, waiting.ID)
		if err := approve(ctx, d, waiting); err == nil {
			t.Fatal("a third approve was accepted away from the gate")
		}
		if recoveryRecord(t, faults.Store, ctx, waiting.ID) != before {
			t.Fatal("a refused approve changed the task")
		}

		// An older plan also creates child tasks with its approval. The retry
		// creates none again.
		f := newCratePlanDispatch(t)
		legacy := f.legacy(t, "plan-resume-legacy")
		faults = &recoveryFaults{mergeIdentityStore: mergeIdentityStore{f.store}}
		f.d.Store = faults
		faults.arm("leave plan gate", "approvePlanAtGate")
		if err := approve(f.ctx, f.d, legacy); !errors.Is(err, errRecoveryRead) {
			t.Fatalf("older plan: first approve err=%v", err)
		}
		faults.requireFailedOnce(t)
		children := recoveryTask(t, f.store, f.ctx, legacy.ID).Children
		if len(children) != 2 {
			t.Fatalf("older plan: children=%+v", children)
		}
		recoveryOK(t, approve(f.ctx, f.d, legacy))
		f.requireLegacyApproved(t, legacy.ID)
		if events := recoveryCount(t, f.store, f.ctx, legacy.ID, "spec.version_approved"); events != 1 || faults.approvals != 1 {
			t.Fatalf("older plan: approval events=%d writes=%d, want the first approval only", events, faults.approvals)
		}
		if created := recoveryCount(t, f.store, f.ctx, legacy.ID, "blueprint.materialized"); created != 1 {
			t.Fatalf("older plan: child creations=%d, want the first one only", created)
		}
	})
	// An automatic approval can commit and then fail before it creates the
	// child tasks. The person's approve creates them before implementation.
	t.Run("children", func(t *testing.T) {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("test")), "demo")
		base := store.NewMemoryWithConfig(&config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main"}}})
		faults := &recoveryFaults{mergeIdentityStore: mergeIdentityStore{base}}
		id := "plan-resume-children"
		recoveryOK(t, base.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskQueued, PlanState: core.PlanNeeded, NextStage: core.StageSpec,
			SetupContract: config.PolicyContract{Risk: optInLowAutoApprovePolicy()}, CreatedAt: time.Now().UTC()}))
		spec, err := base.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "# Older plan", LegacyGate: true,
			Decomposition: json.RawMessage(`[{"id":"SUB-1","repo":"app","summary":"First child"},{"id":"SUB-2","repo":"app","summary":"Second child"}]`)})
		recoveryOK(t, err)
		d := newAutoApproveTestDispatcher(faults)
		recoveryOK(t, d.transitionPlan(ctx, id, core.TaskGateSpec, "", core.StageImplement, &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted}))
		risk, err := taskops.ExecuteWorkOrder(ctx, base, id, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, err := base.CreateRiskOrderCommand(ctx, lease, store.RiskOrderCreateRequest{TaskID: id, Subject: core.RiskOrderSubject{PlanVersion: spec.Version}})
			return order, err
		})
		recoveryOK(t, err)
		completePlanRiskOrder(t, base, ctx, id, risk.ID, riskpolicy.TierLow)

		faults.arm("create children", "maybeAutoApprovePlanAtGate")
		if err := d.dispatchSnapshot(ctx, recoveryTask(t, base, ctx, id), false); !errors.Is(err, errRecoveryRead) {
			t.Fatalf("automatic approval err=%v, want the failed creation", err)
		}
		faults.requireFailedOnce(t)
		waiting := recoveryTask(t, base, ctx, id)
		if approved, _, err := base.GetLatestSpecVersion(ctx, id); err != nil || !approved.Approved || len(waiting.Children) != 0 || waiting.GateKind != core.GateKindPlanApproval {
			t.Fatalf("after the automatic approval approved=%t children=%d gate=%s err=%v", approved.Approved, len(waiting.Children), waiting.GateKind, err)
		}

		// A person's approve that meets the same failure changes nothing.
		person := store.WithActor(ctx, gateOperator)
		before := recoveryRecord(t, base, ctx, id)
		faults.arm("create children", "approvePlanAtGate")
		err = approve(person, d, waiting)
		var committed *InterventionCommittedError
		if !errors.Is(err, errRecoveryRead) || errors.As(err, &committed) || recoveryRecord(t, base, ctx, id) != before {
			t.Fatalf("person's approve err=%v, want the children created before the task leaves its gate", err)
		}
		faults.requireFailedOnce(t)

		d.durableQueue = false
		recoveryOK(t, approve(person, d, waiting))
		current := recoveryTask(t, base, ctx, id)
		if len(current.Children) != 2 || current.State != core.TaskQueued || current.NextStage != core.StageImplement || current.PlanState != core.PlanCompleted {
			t.Fatalf("after the person's approve children=%d task=%s next %s plan %s", len(current.Children), current.State, current.NextStage, current.PlanState)
		}
		if queued := (&cratePlanDispatch{d: d}).queued(); len(queued) != 3 {
			t.Fatalf("queued=%v, want the task and its two children", queued)
		}
		for kind, want := range map[string]int{"spec.version_approved": 1, "plan.auto_approved": 1, "blueprint.materialized": 1} {
			if got := recoveryCount(t, base, ctx, id, kind); got != want {
				t.Fatalf("%s events=%d, want %d", kind, got, want)
			}
		}
	})
	// A late approve of version 1 meets version 2 at the gate. It decides
	// nothing about version 2.
	t.Run("version", func(t *testing.T) {
		ctx, faults, waiting, first, d := interruptedPlanApproval(t, "plan-resume-version", "")
		var before string
		faults.afterPlanRead = func() {
			recoveryOK(t, d.transitionPlan(ctx, waiting.ID, core.TaskInterventionRedirect, core.StageSpec, "", &taskops.PlanStateMove{To: core.PlanNeeded, Cause: core.PlanCausePlanRedirected}))
			_, err := taskops.New(faults.Store).Perform(ctx, waiting.ID, taskops.Command{Kind: core.TaskDispatchStart})
			recoveryOK(t, err)
			job := core.Job{ID: waiting.ID + "-spec-2", TaskID: waiting.ID, Stage: core.StageSpec, State: core.JobPending}
			recoveryOK(t, faults.CreateJob(ctx, job))
			_, err = d.ApplyExternalPlan(ctx, recoveryTask(t, faults.Store, ctx, waiting.ID), job, pipeline.StructuredPlan{Markdown: planReviewSeatsMarkdown, Decomposition: []pipeline.DecompositionItem{}}, "codex", "gpt")
			recoveryOK(t, err)
			before = recoveryRecord(t, faults.Store, ctx, waiting.ID)
		}
		d.durableQueue = false
		err := approve(ctx, d, waiting)
		if before == "" {
			t.Fatal("the newer plan did not arrive between the two steps")
		}
		var committed *InterventionCommittedError
		if !errors.Is(err, store.ErrRefusal) || errors.As(err, &committed) {
			t.Fatalf("late approve err=%v, want a refusal that reports no commit", err)
		}
		if recoveryRecord(t, faults.Store, ctx, waiting.ID) != before {
			t.Fatal("the late approve changed the task that waits with a newer plan")
		}
		drain := &cratePlanDispatch{d: d}
		if _, queued, err := faults.GetGitHubLifecycle(ctx, waiting.ID); err != nil || queued {
			t.Fatalf("issue follow-up after a refused approve queued=%t err=%v", queued, err)
		}
		drain.queued()
		// The control: an approve that read version 2 completes it.
		recoveryOK(t, approve(ctx, d, recoveryTask(t, faults.Store, ctx, waiting.ID)))
		second, _, err := faults.GetLatestSpecVersion(ctx, waiting.ID)
		current := recoveryTask(t, faults.Store, ctx, waiting.ID)
		if err != nil || second.Version != first.Version+1 || !second.Approved || current.NextStage != core.StageImplement || len(drain.queued()) != 1 {
			t.Fatalf("version %d approved=%t next %s err=%v", second.Version, second.Approved, current.NextStage, err)
		}
	})
	// This call writes the approval, and another act then leaves the gate
	// first. The move does nothing, but the approval still counts as committed.
	t.Run("committed", func(t *testing.T) {
		ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
		base := store.NewMemory()
		faults := &recoveryFaults{mergeIdentityStore: mergeIdentityStore{base}}
		task, job := newPlanReviewSeatsTask(t, store.WithWorkspace(ctx, "demo"), base, "plan-resume-committed", true, 1)
		ctx = store.WithWorkspace(ctx, "demo")
		d := New(faults, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "api"}}}, nil)
		d.DisableMemoryQueueForTest()
		_, err := d.ApplyExternalPlan(ctx, task, job, pipeline.StructuredPlan{Markdown: planReviewSeatsMarkdown, Decomposition: []pipeline.DecompositionItem{}}, "codex", "gpt")
		recoveryOK(t, err)
		var before string
		faults.afterApproval = func() {
			_, err := taskops.New(base).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskInterventionApproveSpec, NextStage: core.StageImplement, ProjectStages: true, ApprovedPlanVersion: 1})
			recoveryOK(t, err)
			before = recoveryRecord(t, base, ctx, task.ID)
			// The other act already queued the task, so the transition check
			// that comes before the store's own must still see the gate.
			faults.gateView = task.ID
		}
		err = approve(ctx, d, recoveryTask(t, base, ctx, task.ID))
		var committed *InterventionCommittedError
		if !errors.As(err, &committed) || !errors.Is(err, store.ErrRefusal) {
			t.Fatalf("err=%v, want a refusal after this call's own approval", err)
		}
		if before == "" || recoveryRecord(t, base, ctx, task.ID) != before {
			t.Fatal("the empty move changed the task")
		}
	})
	t.Run("redirect", func(t *testing.T) {
		ctx, faults, waiting, spec, d := interruptedPlanApproval(t, "plan-resume-redirect", "old-head")
		redirect := core.Intervention{TaskID: waiting.ID, Action: core.InterventionRedirect, ReasonCode: "changes", Comment: "Cover the retry."}
		recoveryOK(t, faults.CreateIntervention(ctx, redirect))
		recoveryOK(t, d.HandleIntervention(ctx, waiting, core.Job{ID: waiting.ID + "-spec-1", Stage: core.StageSpec}, redirect))
		current := recoveryTask(t, faults.Store, ctx, waiting.ID)
		if current.State != core.TaskQueued || current.NextStage != core.StageSpec || current.PlanState != core.PlanNeeded {
			t.Fatalf("after the redirect task=%s next %s plan %s, want planning needed", current.State, current.NextStage, current.PlanState)
		}
		interventions, err := faults.ListInterventions(ctx, waiting.ID)
		recoveryOK(t, err)
		if len(interventions) != 1 || interventions[0].Comment != redirect.Comment {
			t.Fatalf("direction=%+v", interventions)
		}
		if kept, ok, err := faults.GetSpecVersion(ctx, waiting.ID, spec.Version); err != nil || !ok || !kept.Approved {
			t.Fatalf("earlier plan=%+v ok=%t err=%v", kept, ok, err)
		}
	})
}

const (
	recoveryApprovedHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	recoveryMovedHead    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	recoveryBase         = "cccccccccccccccccccccccccccccccccccccccc"
	recoveryFixedHead    = "dddddddddddddddddddddddddddddddddddddddd"
	recoveryLaterHead    = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

type refreshDeclarationFixture struct {
	ctx   context.Context
	st    store.Store
	d     *Dispatcher
	id    string
	head  string
	asked []string
}

// newRefreshDeclarationFixture is an approved task whose frozen scope skips the
// review of a clean update, so only a documentation hold can bring one.
func newRefreshDeclarationFixture(t *testing.T, id string) *refreshDeclarationFixture {
	t.Helper()
	f := &refreshDeclarationFixture{ctx: forgeReconcileCtx(), st: store.NewMemory(), id: id, head: recoveryMovedHead}
	recoveryOK(t, f.st.CreateTask(f.ctx, core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskApproved, PolicyVersion: 1,
		ReviewedHeadSHA: recoveryApprovedHead, SetupContract: config.PolicyContract{RefreshReview: config.RefreshReviewNone, MaxBounces: 3, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}, CreatedAt: time.Now().UTC()}))
	recoveryOK(t, f.st.BindTaskApproval(f.ctx, id, recoveryApprovedHead))
	openPullRequest(t, f.st, f.ctx, id, 12, recoveryApprovedHead)
	f.d = New(f.st, &config.Config{Workspace: "test", MaxBounces: 3, WorkOrderQueueTimeout: time.Hour, Repos: []config.Repo{{Name: "app", GitHub: "acme/app", Base: "main"}},
		Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}}}, nil)
	f.d.DisableMemoryQueueForTest()
	forbidMergeCalls(t, f.d)
	f.d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, State: "open", Mergeable: "MERGEABLE", HeadSHA: f.head, HeadRef: "conveyor/" + id, BaseSHA: recoveryBase}, nil
	}
	return f
}

// refresh reads the pull request as a person's task page does.
func (f *refreshDeclarationFixture) refresh(t *testing.T) core.Task {
	t.Helper()
	_, err := f.d.ReadMergeReadiness(f.ctx, recoveryTask(t, f.st, f.ctx, f.id))
	recoveryOK(t, err)
	return recoveryTask(t, f.st, f.ctx, f.id)
}

func (f *refreshDeclarationFixture) claim(t *testing.T, stage core.Stage) core.WorkOrder {
	t.Helper()
	orders, err := f.st.ListTaskWorkOrders(f.ctx, f.id)
	recoveryOK(t, err)
	for _, order := range orders {
		if order.Stage == stage && order.State == core.WorkOrderQueued {
			claimed, err := storetest.ClaimWorkOrder(f.ctx, f.st, order.ID, core.WorkOrderClaim{ClaimantID: "worker-" + order.ID, SessionID: order.ID + "-session", ClientToken: order.ID + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
			recoveryOK(t, err)
			return claimed
		}
	}
	t.Fatalf("no queued %s order in %+v", stage, orders)
	return core.WorkOrder{}
}

func (f *refreshDeclarationFixture) verdict(t *testing.T, order core.WorkOrder, verdict string, assessment *core.DocumentationAssessment) error {
	t.Helper()
	job, err := reviewReadJob(f.ctx, f.st, order)
	recoveryOK(t, err)
	result := pipeline.Review{Verdict: verdict, ReasonCode: "documentation", Summary: "Judged the documentation.", Feedback: "Update the API page.", DocumentationAssessment: assessment}
	if verdict == "changes_requested" {
		result.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP1, Location: "docs/api.md", Problem: "The rules could not be read.", RequestedFix: "Submit again."}}
	}
	return f.d.ApplyExternalReviewPinned(f.ctx, recoveryTask(t, f.st, f.ctx, f.id), job, result, order.ID, order.SessionID, "reviewer", []core.ServedRequirementContext{}, emptyGovernanceAuthority(), true)
}

// requireHeld checks that the moved head waits for a review because of a
// failed declaration read, and that nothing rebound the approval to it.
func (f *refreshDeclarationFixture) requireHeld(t *testing.T, task core.Task) {
	t.Helper()
	evidence, err := f.st.GetDocumentationGateEvidence(f.ctx, f.id, f.head)
	if err != nil || evidence.Status != "unavailable" || evidence.BaseSHA != recoveryBase || !strings.Contains(evidence.RefusalReason, "unknown at base "+recoveryBase) {
		t.Fatalf("evidence=%+v err=%v, want an unavailable declaration at the base commit", evidence, err)
	}
	if !task.ApprovalStale || task.ApprovedHeadSHA != recoveryApprovedHead || task.RefreshHeadSHA != f.head || task.RefreshReviewScope != config.RefreshReviewDelta || task.State != core.TaskQueued && task.State != core.TaskRunning {
		t.Fatalf("task=%s stale=%t approved %s refresh %s/%s, want a held refresh", task.State, task.ApprovalStale, task.ApprovedHeadSHA, task.RefreshHeadSHA, task.RefreshReviewScope)
	}
	if skipped := recoveryCount(t, f.st, f.ctx, f.id, "review.refresh_skipped"); skipped != 0 {
		t.Fatalf("skipped refreshes=%d", skipped)
	}
}

// requireClear checks that the scope skipped the review of the moved head.
func (f *refreshDeclarationFixture) requireClear(t *testing.T, task core.Task) {
	t.Helper()
	if task.State != core.TaskApproved || task.ApprovalStale || task.ApprovedHeadSHA != f.head {
		t.Fatalf("task=%s stale=%t approved %s, want an approval at %s with no hold", task.State, task.ApprovalStale, task.ApprovedHeadSHA, f.head)
	}
	if skipped := recoveryCount(t, f.st, f.ctx, f.id, "review.refresh_skipped"); skipped == 0 {
		t.Fatal("the clear refresh recorded no skip")
	}
}

func TestRefreshDeclaration(t *testing.T) {
	t.Run("unknown", func(t *testing.T) {
		f := newRefreshDeclarationFixture(t, "refresh-unknown")
		f.d.DiscoverDocumentationPolicy = recoveryDocs("unknown", &f.asked)
		task := f.refresh(t)
		if len(f.asked) != 1 || f.asked[0] != recoveryBase {
			t.Fatalf("declaration reads=%v, want one at the base commit", f.asked)
		}
		f.requireHeld(t, task)
	})
	t.Run("absent", func(t *testing.T) {
		for _, state := range []string{"absent", ""} {
			f := newRefreshDeclarationFixture(t, "refresh-absent"+state)
			f.d.DiscoverDocumentationPolicy = recoveryDocs(state, &f.asked)
			task := f.refresh(t)
			if len(f.asked) != 1 {
				t.Fatalf("state %q: declaration reads=%v", state, f.asked)
			}
			f.requireClear(t, task)
			if _, err := f.st.GetDocumentationGateEvidence(f.ctx, f.id, f.head); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("state %q: evidence err=%v, want none", state, err)
			}
		}
	})
	// Another read does not lift the hold. The reviewer sends the change back,
	// and the next submission with a readable declaration does.
	t.Run("recover", func(t *testing.T) {
		f := newRefreshDeclarationFixture(t, "refresh-recover")
		f.d.DiscoverDocumentationPolicy = recoveryDocs("unknown", &f.asked)
		f.requireHeld(t, f.refresh(t))
		f.d.DiscoverDocumentationPolicy = recoveryDocs("present", &f.asked)
		f.requireHeld(t, f.refresh(t))

		order := f.claim(t, core.StageReview)
		recoveryOK(t, startRecoveryStage(f))
		before := recoveryRecord(t, f.st, f.ctx, f.id)
		covered := &core.DocumentationAssessment{Applicable: true, Summary: "The API page covers it.", UpdatedPaths: []string{"docs/api.md"}}
		if err := f.verdict(t, order, "approve", covered); !errors.Is(err, store.ErrDocumentationUnresolved) {
			t.Fatalf("approve under the hold err=%v, want the documentation refusal", err)
		}
		if recoveryRecord(t, f.st, f.ctx, f.id) != before {
			t.Fatal("a refused approval changed the task")
		}
		recoveryOK(t, f.verdict(t, order, "changes_requested", nil))
		if task := recoveryTask(t, f.st, f.ctx, f.id); task.State != core.TaskQueued || task.NextStage != core.StageImplement {
			t.Fatalf("after changes requested task=%s next %s", task.State, task.NextStage)
		}

		recoveryOK(t, f.d.DispatchNow(f.ctx, f.id))
		fix := f.claim(t, core.StageImplement)
		fix.State, fix.HeadSHA = core.WorkOrderSubmitted, recoveryFixedHead
		evidence := core.DocumentationGateEvidence{TaskID: f.id, HeadSHA: recoveryFixedHead, BaseSHA: recoveryBase, ChangedPaths: []string{"internal/api.go", "docs/api.md"},
			PolicyJSON: json.RawMessage(`{"schema_version":1,"docs":[{"path":"docs/api.md","governs":["internal/**"]}],"rule":{"none_statement":"docs: none"}}`)}
		_, err := taskops.ExecuteWorkOrder(f.ctx, f.st, f.id, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
			return f.st.SubmitImplementationCommand(f.ctx, lease, store.ImplementationSubmission{Order: fix, EndedAt: time.Now().UTC(), DocumentationChecked: true, DocumentationEvidence: &evidence})
		})
		recoveryOK(t, err)
		recoveryOK(t, f.st.AdvanceTaskRefreshHead(f.ctx, f.id, recoveryFixedHead))
		recoveryOK(t, startRecoveryStage(f))
		_, err = taskops.New(f.st).Perform(f.ctx, f.id, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
		recoveryOK(t, err)
		f.head = recoveryFixedHead
		recoveryOK(t, f.d.DispatchNow(f.ctx, f.id))
		clean := f.claim(t, core.StageReview)
		// A running check keeps the approved task open, so new commits can
		// still arrive.
		f.d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
			return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "e2e", State: githubtrigger.CheckPending}}}, nil
		}
		f.d.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
			var target githubtrigger.SubmissionPullRequest
			target.Number, target.Head.SHA, target.Head.Ref, target.Base.Ref, target.Base.SHA = 12, f.head, "conveyor/"+f.id, "main", recoveryBase
			return target, nil
		}
		f.d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/api.go", "docs/api.md"}, nil
		}
		recoveryOK(t, f.verdict(t, clean, "approve", covered))
		if task := recoveryTask(t, f.st, f.ctx, f.id); task.State != core.TaskApproved || task.ApprovedHeadSHA != recoveryFixedHead {
			t.Fatalf("after the clean submission task=%s head %s", task.State, task.ApprovedHeadSHA)
		}
		f.head = recoveryLaterHead
		task := f.refresh(t)
		later, err := f.st.GetDocumentationGateEvidence(f.ctx, f.id, recoveryLaterHead)
		if err != nil || later.Status != "" || len(later.MatchedPaths) != 1 {
			t.Fatalf("later refresh evidence=%+v err=%v, want a readable declaration with no hold", later, err)
		}
		f.requireClear(t, task)
	})
}

// startRecoveryStage marks the queued stage as running, as a claim through the
// work-order service does.
func startRecoveryStage(f *refreshDeclarationFixture) error {
	task, err := f.st.GetTask(f.ctx, f.id)
	if err != nil || task.State == core.TaskRunning {
		return err
	}
	_, err = taskops.New(f.st).Perform(f.ctx, f.id, taskops.Command{Kind: core.TaskDispatchStart})
	return err
}

func TestPublicationRead(t *testing.T) {
	fixture := func(t *testing.T, verdict string, settled bool) (context.Context, *recoveryFaults, *reviewPublicationWorker, core.ReviewPublication, *[]githubtrigger.ReviewPublication) {
		t.Helper()
		ctx, st, worker, publication := reviewPublicationFixture(t, verdict)
		// The row belongs to a round of several seats, so only the recorded
		// round result can give the final status.
		publication.ReviewRound, publication.ReviewSeat = 2, 1
		recoveryOK(t, st.UpdateReviewPublication(ctx, publication))
		if settled {
			recoveryOK(t, st.AppendEvent(ctx, core.Event{TaskID: publication.TaskID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 2, "verdict": verdict})}))
		}
		faults := &recoveryFaults{mergeIdentityStore: mergeIdentityStore{st}}
		worker.dispatcher.Store = faults
		posts := &[]githubtrigger.ReviewPublication{}
		worker.dispatcher.PublishReview = func(_ context.Context, sent githubtrigger.ReviewPublication) (githubtrigger.ReviewPublicationResult, error) {
			*posts = append(*posts, sent)
			return githubtrigger.ReviewPublicationResult{CommentID: 44, ReviewedCommitSHA: "judged"}, nil
		}
		return ctx, faults, worker, publication, posts
	}
	t.Run("retry", func(t *testing.T) {
		for verdict, status := range map[string]string{"approve": "success", "changes_requested": "failure"} {
			ctx, faults, worker, publication, posts := fixture(t, verdict, true)
			faults.arm("events", "Work")
			if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)); !errors.Is(err, errRecoveryRead) || len(*posts) != 0 {
				t.Fatalf("%s: err=%v posts=%+v, want the read error before anything is posted", verdict, err, *posts)
			}
			faults.requireFailedOnce(t)
			row, err := faults.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
			recoveryOK(t, err)
			if row.State != core.ReviewPublicationRetrying || row.LastError != errRecoveryRead.Error() || row.Attempts != 1 || row.CommentID != 0 {
				t.Fatalf("%s: row after the failed read=%+v", verdict, row)
			}
			recoveryOK(t, worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 2)))
			row, err = faults.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
			recoveryOK(t, err)
			if len(*posts) != 1 || (*posts)[0].StatusState != status || row.State != core.ReviewPublicationPublished || row.CommentID != 44 || row.Attempts != 2 || row.LastError != "" {
				t.Fatalf("%s: posts=%+v row=%+v, want %s published once", verdict, *posts, row, status)
			}
		}
		// A round that is still open keeps its pending status.
		ctx, _, worker, publication, posts := fixture(t, "approve", false)
		recoveryOK(t, worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)))
		if len(*posts) != 1 || (*posts)[0].StatusState != "pending" {
			t.Fatalf("open round posts=%+v, want pending", *posts)
		}
	})
	t.Run("last", func(t *testing.T) {
		ctx, faults, worker, publication, posts := fixture(t, "approve", true)
		faults.arm("events", "Work")
		if err := worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 5)); !errors.Is(err, errRecoveryRead) || len(*posts) != 0 {
			t.Fatalf("err=%v posts=%+v", err, *posts)
		}
		faults.requireFailedOnce(t)
		row, err := faults.GetReviewPublication(ctx, publication.ReviewWorkOrderID)
		recoveryOK(t, err)
		if row.State != core.ReviewPublicationFailed || row.LastError != errRecoveryRead.Error() {
			t.Fatalf("row after the last attempt=%+v, want failed", row)
		}
		recoveryOK(t, worker.Work(ctx, reviewPublicationJob(publication.ReviewWorkOrderID, 1)))
		if row, err = faults.GetReviewPublication(ctx, publication.ReviewWorkOrderID); err != nil || row.State != core.ReviewPublicationPublished || len(*posts) != 1 || (*posts)[0].StatusState != "success" {
			t.Fatalf("recovered row=%+v posts=%+v err=%v", row, *posts, err)
		}
	})
}

func TestPriorOutputRead(t *testing.T) {
	agent := &sequenceAgent{outputs: []string{"```conveyor:triage\n{\"class\":\"feature\",\"route\":\"proceed\",\"summary\":\"Ready.\"}\n```"}}
	f := newLabelFixture(t, agent)
	task := f.task(t, "prior-output", core.StageTriage, "Title", "Body", labelTestSource)
	recoveryOK(t, f.st.AppendEvent(f.ctx, core.Event{TaskID: task.ID, Kind: "triage.output_invalid", Payload: core.JSONPayload(map[string]string{"error": "route is missing"})}))
	faults := &recoveryFaults{mergeIdentityStore: mergeIdentityStore{f.st}}
	f.d.Store = faults
	f.d.DisableMemoryQueueForTest()
	faults.arm("events", "buildStageInput")
	if err := f.d.runTriage(f.ctx, f.cfg, task); !errors.Is(err, errRecoveryRead) || !strings.Contains(err.Error(), "previous output") || len(agent.inputs) != 0 {
		t.Fatalf("err=%v model calls=%d, want the read error before the model runs", err, len(agent.inputs))
	}
	faults.requireFailedOnce(t)
	if failed := recoveryCount(t, f.st, f.ctx, task.ID, "artifact.context_failed"); failed != 1 {
		t.Fatalf("input failures recorded=%d", failed)
	}
	if current := recoveryTask(t, f.st, f.ctx, task.ID); current.State != core.TaskQueued || current.NextStage != core.StageTriage {
		t.Fatalf("task=%s next %s, want it to wait for triage", current.State, current.NextStage)
	}
	recoveryOK(t, f.d.runTriage(f.ctx, f.cfg, recoveryTask(t, f.st, f.ctx, task.ID)))
	if len(agent.inputs) != 1 || !strings.Contains(agent.inputs[0].Prompt, "# Previous output rejected") || !strings.Contains(agent.inputs[0].Prompt, "route is missing") {
		t.Fatalf("model calls=%d, want one that carries the rejection note", len(agent.inputs))
	}
}

type headReadFixture struct {
	ctx    context.Context
	faults *recoveryFaults
	d      *Dispatcher
	forge  *gateForge
	id     string
	asked  []string
}

// newHeadReadFixture is a task at the merge gate whose reviewed commit is only
// in the event log, so every act there has to read the log to know it.
func newHeadReadFixture(t *testing.T, id string, enforce bool) *headReadFixture {
	t.Helper()
	f := &headReadFixture{ctx: store.WithActor(forgeReconcileCtx(), gateOperator), faults: &recoveryFaults{mergeIdentityStore: mergeIdentityStore{store.NewMemory()}}, id: id}
	st := f.faults.mergeIdentityStore
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, NextStage: core.StageReview,
		MergeApproval: true, PolicyVersion: 1, CreatedAt: time.Now().UTC()}
	if enforce {
		task.SetupContract = config.PolicyContract{Risk: riskPolicyFor(riskpolicy.ModeEnforce)}
	}
	recoveryOK(t, st.CreateTask(f.ctx, task))
	if enforce {
		recordPathRating(t, st, f.ctx, id, riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierLow, 0})
	}
	_, err := taskops.New(st).Perform(f.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	recoveryOK(t, err)
	openPullRequest(t, st, f.ctx, id, 7, gateHead)
	createReviewRound(t, st, f.ctx, id, 1)
	f.d = newForgeDispatcher(f.faults)
	f.d.DisableMemoryQueueForTest()
	f.d.DiscoverDocumentationPolicy = recoveryDocs("absent", &f.asked)
	f.forge = &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, BaseSHA: "base", HeadRef: task.Branch, URL: "https://github.test/acme/app/pull/7"}}
	f.d.ViewPullRequest, f.d.RequestMerge = f.forge.view, f.forge.merge
	if current := f.task(t); current.ReviewedHeadSHA != "" || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval {
		t.Fatalf("fixture task=%s gate %s head %q", current.State, current.GateKind, current.ReviewedHeadSHA)
	}
	return f
}

func (f *headReadFixture) task(t *testing.T) core.Task {
	t.Helper()
	return recoveryTask(t, f.faults.Store, f.ctx, f.id)
}

func (f *headReadFixture) merged() {
	f.forge.pr.Merged, f.forge.pr.State, f.forge.pr.MergeCommitSHA, f.forge.pr.MergedBy = true, "closed", "landed", "github-operator"
}

func (f *headReadFixture) moved() { f.forge.pr.HeadSHA = movedHead }

// requested records the merge request that a person's earlier act sent.
func (f *headReadFixture) requested(t *testing.T) {
	t.Helper()
	recoveryOK(t, f.faults.AppendEvent(f.ctx, core.Event{TaskID: f.id, Kind: "merge.requested", Payload: core.JSONPayload(map[string]any{
		"gate_kind": core.GateKindMergeApproval, "head_sha": gateHead, "approving_operator_user_id": "usr-approver", "approving_operator_display_name": "Approving Operator"})}))
}

func (f *headReadFixture) approve(t *testing.T) error {
	return f.d.HandleIntervention(f.ctx, f.task(t), core.Job{}, core.Intervention{TaskID: f.id, Action: core.InterventionApprove, ReasonCode: "approved"})
}

func (f *headReadFixture) mergeAtGate(t *testing.T) error {
	_, err := f.d.MergeAtGate(f.ctx, f.task(t), gateOperator)
	return err
}

func (f *headReadFixture) personRead(t *testing.T) error {
	readiness, err := f.d.ReadMergeReadiness(f.ctx, f.task(t))
	if err != nil && readiness != (MergeReadiness{}) {
		t.Fatalf("a failed read still answered %+v", readiness)
	}
	return err
}

func (f *headReadFixture) basePush(*testing.T) error {
	return f.d.ApplyBasePushDelivery(f.ctx, "acme/app", "refs/heads/main")
}

func (f *headReadFixture) checks(*testing.T) error {
	return f.d.ApplyChecksDelivery(f.ctx, "acme/app", f.forge.pr.HeadSHA, []string{f.forge.pr.HeadRef})
}

func (f *headReadFixture) observe(t *testing.T) error {
	matched, err := f.d.ReconcileObservedPullRequest(store.WithActor(f.ctx, store.SystemActor()), "app", "acme/app", f.id, f.forge.pr)
	if err == nil && !matched {
		t.Fatal("the observed merge was not matched and stated no error")
	}
	return err
}

// refuse fails the head read that caller makes during act, and checks that
// the act states the error and leaves every record as it was.
func (f *headReadFixture) refuse(t *testing.T, caller string, act func(*testing.T) error) {
	t.Helper()
	before, merges, asked, writes := recoveryRecord(t, f.faults.Store, f.ctx, f.id), f.forge.merges, len(f.asked), f.faults.policyWrites
	f.faults.arm("reviewed head", caller)
	err := act(t)
	var unread *reviewedHeadReadError
	if !errors.Is(err, errRecoveryRead) || !errors.As(err, &unread) {
		t.Fatalf("err=%v, want the failed read of the reviewed commit", err)
	}
	f.faults.requireFailedOnce(t)
	var committed *InterventionCommittedError
	if errors.As(err, &committed) {
		t.Fatalf("err=%v claims a committed act", err)
	}
	if recoveryRecord(t, f.faults.Store, f.ctx, f.id) != before {
		t.Fatal("an act that could not read the reviewed commit changed the task")
	}
	if f.forge.merges != merges || len(f.asked) != asked || f.faults.policyWrites != writes {
		t.Fatalf("after the failed read merges=%d declaration reads=%d policy writes=%d, want none", f.forge.merges-merges, len(f.asked)-asked, f.faults.policyWrites-writes)
	}
}

func TestHeadRead(t *testing.T) {
	type act struct {
		name string
		do   func(*headReadFixture, *testing.T) error
	}
	approve := act{"approve", (*headReadFixture).approve}
	mergeAct := act{"merge", (*headReadFixture).mergeAtGate}
	person := act{"person", (*headReadFixture).personRead}
	push := act{"base push", (*headReadFixture).basePush}
	checks := act{"check delivery", (*headReadFixture).checks}
	monitored := act{"monitor", (*headReadFixture).observe}
	alreadyMerged := func(err error) bool {
		var invalid *core.ErrInvalidTransition
		return errors.As(err, &invalid)
	}
	requireMerged := func(t *testing.T, f *headReadFixture) {
		t.Helper()
		if current := f.task(t); current.State != core.TaskMerged {
			t.Fatalf("task=%s, want the retry to complete the merge", current.State)
		}
	}

	t.Run("approve", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-approve", false)
		f.refuse(t, "handleIntervention", f.approve)
		recoveryOK(t, f.approve(t))
		if current := f.task(t); current.State != core.TaskApproved || current.ApprovedHeadSHA != gateHead {
			t.Fatalf("task=%s head %q", current.State, current.ApprovedHeadSHA)
		}
	})
	t.Run("peek", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-peek-person", false)
		f.refuse(t, "peekGateMergeReadinessLocked", f.personRead)
		if readiness, err := f.d.ReadMergeReadiness(f.ctx, f.task(t)); err != nil || readiness.State != "MERGEABLE" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		f = newHeadReadFixture(t, "head-peek-merge", false)
		f.refuse(t, "peekGateMergeReadinessLocked", f.mergeAtGate)
		recoveryOK(t, f.mergeAtGate(t))
		requireMerged(t, f)
		if f.forge.merges != 1 {
			t.Fatalf("merges=%d", f.forge.merges)
		}
		// The count of an enforcing task takes its own look before it records.
		f = newHeadReadFixture(t, "head-peek-count", true)
		count := func(t *testing.T) error {
			evaluation := store.ApprovalEvaluation{Enforced: true, Head: gateHead, ReviewRound: 1}
			evaluation.Status.ProspectiveEligible = true
			_, err := f.d.recordApprovalLocked(f.ctx, f.task(t), "usr-approver", f.forge.pr, "merge", evaluation)
			return err
		}
		f.refuse(t, "peekGateMergeReadinessLocked", count)
		// The store counts an approval only at a commit that the task itself
		// names, so the retry gets past the look and then meets that rule.
		var notReady *ErrGateMergeNotReady
		if err := count(t); !errors.Is(err, store.ErrRefusal) || errors.As(err, &notReady) || errors.Is(err, errRecoveryRead) {
			t.Fatalf("count retry err=%v, want the store's own refusal", err)
		}
		// An enforcing task's status is evaluated after a read that answered,
		// and only then.
		for _, tc := range []act{person, mergeAct} {
			f = newHeadReadFixture(t, "head-peek-status-"+tc.name, true)
			f.refuse(t, "peekGateMergeReadinessLocked", func(t *testing.T) error { return tc.do(f, t) })
			_ = tc.do(f, t)
			if f.faults.policyWrites == 0 {
				t.Fatalf("%s: the retry evaluated no policy status", tc.name)
			}
		}
	})
	t.Run("moved", func(t *testing.T) {
		for _, tc := range []act{push, checks, mergeAct, approve} {
			f := newHeadReadFixture(t, "head-moved", false)
			f.moved()
			f.refuse(t, "refreshMovedGateHeadLocked", func(t *testing.T) error { return tc.do(f, t) })
			err := tc.do(f, t)
			var notReady *ErrGateMergeNotReady
			if err != nil && (!errors.As(err, &notReady) || notReady.Refresh != GateRefreshStarted) {
				t.Fatalf("%s: retry err=%v", tc.name, err)
			}
			assertGateRefreshStarted(t, f.faults.Store, f.ctx, f.id, f.forge, core.StageReview)
		}
	})
	t.Run("baseline", func(t *testing.T) {
		for _, tc := range []act{mergeAct, push} {
			f := newHeadReadFixture(t, "head-baseline", false)
			f.moved()
			f.refuse(t, "beginRefreshOutcomeLocked", func(t *testing.T) error { return tc.do(f, t) })
			_ = tc.do(f, t)
			assertGateRefreshStarted(t, f.faults.Store, f.ctx, f.id, f.forge, core.StageReview)
			if len(f.asked) != 1 {
				t.Fatalf("%s: declaration reads=%d", tc.name, len(f.asked))
			}
		}
		// The status that follows a refresh is evaluated only when the
		// reviewed commit was read. The control is a refresh with no new head.
		f := newHeadReadFixture(t, "head-baseline-status", true)
		begin := func(t *testing.T) error {
			_, _, err := f.d.beginRefreshOutcomeLocked(f.ctx, f.task(t), f.forge.pr, "head-changed", false)
			return err
		}
		f.refuse(t, "beginRefreshOutcomeLocked", begin)
		if err := begin(t); err == nil || !strings.Contains(err.Error(), "distinct") || f.faults.policyWrites == 0 {
			t.Fatalf("control err=%v policy writes=%d", err, f.faults.policyWrites)
		}
	})
	t.Run("final", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-final", false)
		f.refuse(t, "refuseApproveOnMovedHeadLocked", f.approve)
		if f.faults.readsBefore == 0 {
			t.Fatal("the final comparison was the first read")
		}
		recoveryOK(t, f.approve(t))
		if current := f.task(t); current.State != core.TaskApproved {
			t.Fatalf("task=%s", current.State)
		}
	})
	t.Run("pending", func(t *testing.T) {
		for _, tc := range []act{monitored, approve, person, mergeAct} {
			f := newHeadReadFixture(t, "head-pending", false)
			f.requested(t)
			f.merged()
			f.refuse(t, "creditPendingGateMergeLocked", func(t *testing.T) error { return tc.do(f, t) })
			if err := tc.do(f, t); err != nil && !alreadyMerged(err) {
				t.Fatalf("%s: retry err=%v", tc.name, err)
			}
			assertGateMergedBy(t, f.faults.Store, f.ctx, f.id, "usr-approver")
		}
	})
	t.Run("merged", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-merged", false)
		f.merged()
		f.refuse(t, "reconcileGateMergedLocked", f.mergeAtGate)
		recoveryOK(t, f.mergeAtGate(t))
		assertRecoveredOutside(t, f.faults.Store, f.ctx, f.id)
	})
	t.Run("visible", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-visible", true)
		f.requested(t)
		f.merged()
		f.refuse(t, "creditVisibleGateMergeLocked", f.approve)
		if err := f.approve(t); !alreadyMerged(err) {
			t.Fatalf("retry err=%v, want the merge to be complete already", err)
		}
		requireMerged(t, f)
	})
	t.Run("readiness", func(t *testing.T) {
		for _, tc := range []act{person, push, checks} {
			f := newHeadReadFixture(t, "head-readiness", false)
			f.merged()
			f.refuse(t, "readMergeReadinessLocked", func(t *testing.T) error { return tc.do(f, t) })
			recoveryOK(t, tc.do(f, t))
			assertRecoveredOutside(t, f.faults.Store, f.ctx, f.id)
		}
		// The sweep logs a task's failure and goes on, so it is checked by
		// what it counts.
		f := newHeadReadFixture(t, "head-readiness-sweep", false)
		f.merged()
		before := recoveryRecord(t, f.faults.Store, f.ctx, f.id)
		f.faults.arm("reviewed head", "readMergeReadinessLocked")
		if n, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil || n != 0 {
			t.Fatalf("sweep n=%d err=%v", n, err)
		}
		f.faults.requireFailedOnce(t)
		if recoveryRecord(t, f.faults.Store, f.ctx, f.id) != before {
			t.Fatal("a failed sweep changed the task")
		}
		if n, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil || n != 1 {
			t.Fatalf("next sweep n=%d err=%v", n, err)
		}
		requireMerged(t, f)
	})
	t.Run("monitor", func(t *testing.T) {
		f := newHeadReadFixture(t, "head-monitor", false)
		f.merged()
		f.refuse(t, "ReconcileObservedPullRequest", f.observe)
		recoveryOK(t, f.observe(t))
		assertRecoveredOutside(t, f.faults.Store, f.ctx, f.id)
	})
	t.Run("cause", func(t *testing.T) {
		// The rated commit of an enforcing task has no status row yet, so a
		// status that the refused act queues shows as a new row.
		unready := func(t *testing.T, id string) *headReadFixture {
			t.Helper()
			f := newHeadReadFixture(t, id, true)
			f.forge.pr.HeadSHA = ""
			if rows := recoveryPolicyRows(t, f); rows != 0 {
				t.Fatalf("policy status rows before the act=%d", rows)
			}
			return f
		}
		requireStatus := func(t *testing.T, f *headReadFixture) {
			t.Helper()
			requireUnknownCause(t, f.mergeAtGate(t), GateUnknownHeadMissing)
			if rows := recoveryPolicyRows(t, f); f.faults.policyWrites != 1 || rows != 1 || f.forge.merges != 0 {
				t.Fatalf("after a refusal that was read in full policy writes=%d rows=%d merges=%d, want one status", f.faults.policyWrites, rows, f.forge.merges)
			}
		}
		for _, read := range []string{"reviewed head", "orders"} {
			f := unready(t, "head-cause")
			requireFailedCause(t, f.faults, f.ctx, f.id, read, f.mergeAtGate)
			requireStatus(t, f)
		}
		// The control is the same refusal with no failed read.
		requireStatus(t, unready(t, "head-cause-control"))
	})
}

func recoveryPolicyRows(t *testing.T, f *headReadFixture) int {
	t.Helper()
	rows, err := f.faults.ListReviewPolicyStatuses(f.ctx, f.id)
	recoveryOK(t, err)
	return len(rows)
}

func requireUnknownCause(t *testing.T, err error, want GateUnknownCause) {
	t.Helper()
	var notReady *ErrGateMergeNotReady
	if !errors.As(err, &notReady) || notReady.State != "UNKNOWN" || notReady.Cause != want {
		t.Fatalf("err=%v refusal=%+v, want UNKNOWN with cause %q", err, notReady, want)
	}
}

// requireFailedCause fails the read that only explains a refusal. The refusal
// stands without a cause, no policy status is queued, nothing is recorded, and
// the log names the failure.
func requireFailedCause(t *testing.T, faults *recoveryFaults, ctx context.Context, id, method string, act func(*testing.T) error) {
	t.Helper()
	before, writes := recoveryRecord(t, faults.Store, ctx, id), faults.policyWrites
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	faults.arm(method, "gateUnknownCause")
	err := act(t)
	log.SetOutput(previous)
	requireUnknownCause(t, err, "")
	faults.requireFailedOnce(t)
	if faults.policyWrites != writes {
		t.Fatalf("policy writes after the failed explanation=%d, want none", faults.policyWrites-writes)
	}
	if recoveryRecord(t, faults.Store, ctx, id) != before {
		t.Fatal("a refused act changed the task")
	}
	if text := logged.String(); !strings.Contains(text, "gate readiness cause for "+id) || !strings.Contains(text, errRecoveryRead.Error()) {
		t.Fatalf("log=%q, want the failed read", text)
	}
}

func TestApprovalCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		fix  bool
		pull func(*githubtrigger.PullRequest)
		want GateUnknownCause
	}{
		{name: "open conflict fix", fix: true, want: GateUnknownFixPending},
		{name: "missing head", pull: func(pr *githubtrigger.PullRequest) { pr.HeadSHA = "" }, want: GateUnknownHeadMissing},
		{name: "GitHub does not know", pull: func(pr *githubtrigger.PullRequest) { pr.Mergeable = "UNKNOWN" }},
	} {
		ctx, st, task, d, forge := riskGateFixture(t, "approval-cause", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
		faults := &recoveryFaults{mergeIdentityStore: st.(mergeIdentityStore)}
		d.Store = faults
		if tc.fix {
			job := core.Job{ID: task.ID + "-fix", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
			recoveryOK(t, st.CreateJob(ctx, job))
			recoveryOK(t, storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict"}))
		}
		if tc.pull != nil {
			tc.pull(&forge.pr)
		}
		record := func(*testing.T) error {
			_, err := d.RecordApproval(ctx, task, gateOperator, gateHead)
			return err
		}
		before := recoveryRecord(t, st, ctx, task.ID)
		// A refusal that was read in full evaluates the policy status, on the
		// first try and on the retry.
		requireRead := func(want int) {
			t.Helper()
			requireUnknownCause(t, record(t), tc.want)
			if faults.policyWrites != want {
				t.Fatalf("%s: policy writes=%d, want %d", tc.name, faults.policyWrites, want)
			}
		}
		requireRead(1)
		if recoveryRecord(t, st, ctx, task.ID) != before {
			t.Fatalf("%s: a refused approval changed the task", tc.name)
		}
		requireFailedCause(t, faults, ctx, task.ID, "orders", record)
		requireRead(2)
	}
	// The same act at a ready head records the approval.
	ctx, st, task, d, _ := riskGateFixture(t, "approval-cause-ready", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
	if _, err := d.RecordApproval(ctx, task, gateOperator, gateHead); err != nil {
		t.Fatal(err)
	}
	if approvals, err := st.ListTaskApprovals(ctx, task.ID); err != nil || len(approvals) != 1 {
		t.Fatalf("approvals=%+v err=%v", approvals, err)
	}
}
