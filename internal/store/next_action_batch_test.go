package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// countingStore counts every store call the next-action assembler can make
// and records the task IDs each batched read was asked for
// (component-work-orders, Next action, Bounded store calls).
type countingStore struct {
	store.Store
	mu    sync.Mutex
	calls map[string]int
	args  map[string][][]string
	// evidenceErr fails the agent review evidence read when it is set.
	evidenceErr error
}

func newCountingStore(inner store.Store) *countingStore {
	return &countingStore{Store: inner, calls: map[string]int{}, args: map[string][][]string{}}
}

func (c *countingStore) count(name string, ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls[name]++
	c.args[name] = append(c.args[name], append([]string(nil), ids...))
}

func (c *countingStore) reset() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.calls
	c.calls, c.args = map[string]int{}, map[string][][]string{}
	return out
}

func (c *countingStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	c.count("GetTask", []string{id})
	return c.Store.GetTask(ctx, id)
}

func (c *countingStore) ListTasksFilteredWithoutBody(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	c.count("ListTasksFilteredWithoutBody", nil)
	return c.Store.ListTasksFilteredWithoutBody(ctx, filter)
}

func (c *countingStore) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	c.count("ListTasksFiltered", nil)
	return c.Store.ListTasksFiltered(ctx, filter)
}

func (c *countingStore) ListEvents(ctx context.Context, id string) ([]core.Event, error) {
	c.count("ListEvents", []string{id})
	return c.Store.ListEvents(ctx, id)
}

func (c *countingStore) ListCompactEvents(ctx context.Context, id string) ([]core.Event, error) {
	c.count("ListCompactEvents", []string{id})
	return c.Store.ListCompactEvents(ctx, id)
}

func (c *countingStore) ListWorkOrdersForTasks(ctx context.Context, ids []string) ([]core.WorkOrder, error) {
	c.count("ListWorkOrdersForTasks", ids)
	return c.Store.ListWorkOrdersForTasks(ctx, ids)
}

func (c *countingStore) ListActivityMarkersForTasks(ctx context.Context, ids []string) ([]store.ActivityMarker, error) {
	c.count("ListActivityMarkersForTasks", ids)
	return c.Store.ListActivityMarkersForTasks(ctx, ids)
}

func (c *countingStore) ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error) {
	c.count("ListPendingProposals", nil)
	return c.Store.ListPendingProposals(ctx)
}

func (c *countingStore) ListPendingProposalsForDocuments(ctx context.Context, ids []string) ([]core.PendingProposal, error) {
	c.count("ListPendingProposalsForDocuments", ids)
	return c.Store.ListPendingProposalsForDocuments(ctx, ids)
}

func (c *countingStore) ListDependencyBlockers(ctx context.Context, ids []string) (map[string]store.DependencyBlockers, error) {
	c.count("ListDependencyBlockers", ids)
	return c.Store.ListDependencyBlockers(ctx, ids)
}

func (c *countingStore) ListOpenDependents(ctx context.Context, ids []string) ([]store.TaskHead, error) {
	c.count("ListOpenDependents", ids)
	return c.Store.ListOpenDependents(ctx, ids)
}

func (c *countingStore) ListTaskHeads(ctx context.Context, ids []string) (map[string]store.TaskHead, error) {
	c.count("ListTaskHeads", ids)
	return c.Store.ListTaskHeads(ctx, ids)
}

func (c *countingStore) ListNextActionEvents(ctx context.Context, ids []string) (map[string][]core.Event, error) {
	c.count("ListNextActionEvents", ids)
	return c.Store.ListNextActionEvents(ctx, ids)
}

func (c *countingStore) ListNextActionHistory(ctx context.Context, ids []string) (map[string]store.NextActionHistory, error) {
	c.count("ListNextActionHistory", ids)
	return c.Store.ListNextActionHistory(ctx, ids)
}

func (c *countingStore) ListAgentReviewEvidence(ctx context.Context, ids []string) (map[string][]core.Event, error) {
	c.count("ListAgentReviewEvidence", ids)
	if c.evidenceErr != nil {
		return nil, c.evidenceErr
	}
	return c.Store.ListAgentReviewEvidence(ctx, ids)
}

func (c *countingStore) ListRiskRatingsForTasks(ctx context.Context, ids []string) (map[string][]core.RiskRating, error) {
	c.count("ListRiskRatingsForTasks", ids)
	return c.Store.ListRiskRatingsForTasks(ctx, ids)
}

func (c *countingStore) ListLatestSpecVersionNumbers(ctx context.Context, ids []string) (map[string]int, error) {
	c.count("ListLatestSpecVersionNumbers", ids)
	return c.Store.ListLatestSpecVersionNumbers(ctx, ids)
}

func (c *countingStore) GetLatestSpecVersion(ctx context.Context, id string) (core.SpecVersion, bool, error) {
	c.count("GetLatestSpecVersion", []string{id})
	return c.Store.GetLatestSpecVersion(ctx, id)
}

func (c *countingStore) ListTaskContextProposals(ctx context.Context, taskID string, state core.TaskContextProposalState) ([]core.TaskContextProposal, error) {
	c.count("ListTaskContextProposals", []string{taskID})
	return c.Store.ListTaskContextProposals(ctx, taskID, state)
}

func (c *countingStore) ListTaskContextDesignPins(ctx context.Context, ids, documents []string) (map[string]map[string]int, error) {
	c.count("ListTaskContextDesignPins", ids)
	return c.Store.ListTaskContextDesignPins(ctx, ids, documents)
}

func (c *countingStore) ListDocumentHeads(ctx context.Context, ids []string) (map[string]store.DocumentHead, error) {
	c.count("ListDocumentHeads", ids)
	return c.Store.ListDocumentHeads(ctx, ids)
}

func (c *countingStore) ListCitedDecisions(ctx context.Context, ids []string) (map[string]core.Decision, error) {
	c.count("ListCitedDecisions", ids)
	return c.Store.ListCitedDecisions(ctx, ids)
}

func (c *countingStore) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	c.count("GetRequirement", []string{id})
	return c.Store.GetRequirement(ctx, id)
}

func (c *countingStore) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	c.count("GetSystemDesign", []string{id})
	return c.Store.GetSystemDesign(ctx, id)
}

func (c *countingStore) ReadVerificationReview(ctx context.Context, taskID, orderID string) (store.VerificationReviewState, error) {
	c.count("ReadVerificationReview", []string{taskID})
	return c.Store.(store.VerificationReviewReader).ReadVerificationReview(ctx, taskID, orderID)
}

func (c *countingStore) ReadVerificationReviews(ctx context.Context, refs []store.VerificationReviewRef) (map[string]store.VerificationReviewState, error) {
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.TaskID)
	}
	c.count("ReadVerificationReviews", ids)
	return c.Store.(store.VerificationReviewBatchReader).ReadVerificationReviews(ctx, refs)
}

// maxBatchCalls bounds each batched read: the order read runs once for the
// request and once for dependants outside it; every other read runs at most
// once (component-work-orders, Next action, Bounded store calls).
func maxBatchCalls(name string) int {
	if name == "ListWorkOrdersForTasks" {
		return 2
	}
	return 1
}

// perTaskReads are the reads a batching store never issues from the
// assembler (component-work-orders, Next action, Bounded store calls).
var perTaskReads = []string{"GetTask", "ListEvents", "ListCompactEvents", "GetLatestSpecVersion", "GetRequirement", "GetSystemDesign", "ReadVerificationReview", "ListNextActionEvents"}

// fullHistoryStore is the oracle: it replaces the bounded history read with
// the previous fold over each task's full ListEvents history.
type fullHistoryStore struct{ store.Store }

func (f fullHistoryStore) ListNextActionHistory(ctx context.Context, ids []string) (map[string]store.NextActionHistory, error) {
	out := map[string]store.NextActionHistory{}
	for _, id := range ids {
		events, err := f.Store.ListEvents(ctx, id)
		if err != nil {
			return nil, err
		}
		var kinds []core.Event
		for _, event := range events {
			if store.NextActionEventKind(event.Kind) {
				kinds = append(kinds, event)
			}
		}
		orders, err := f.Store.ListWorkOrdersForTasks(ctx, []string{id})
		if err != nil {
			return nil, err
		}
		out[id] = store.FoldNextActionHistory(kinds, orders)
	}
	return out, nil
}

func (f fullHistoryStore) ReadVerificationReviews(ctx context.Context, refs []store.VerificationReviewRef) (map[string]store.VerificationReviewState, error) {
	return f.Store.(store.VerificationReviewBatchReader).ReadVerificationReviews(ctx, refs)
}

func (f fullHistoryStore) ReadVerificationReview(ctx context.Context, taskID, orderID string) (store.VerificationReviewState, error) {
	return f.Store.(store.VerificationReviewReader).ReadVerificationReview(ctx, taskID, orderID)
}

var batchCapabilities = map[core.Capability]bool{core.CapabilityOperateGates: true, core.CapabilityConfirmDocuments: true, core.CapabilityRecoverWork: true}

type batchFixture struct {
	st        store.Store
	ctx       context.Context
	workspace string
	now       time.Time
	// kinds is the next action every fixture task must project.
	kinds map[string]string
	// requested are the tasks a batch read projects; off-request dependants
	// stay outside it.
	requested []core.Task
	seq       int
	// reqSeq numbers requirements so repeated copies in one store never
	// share an ID, which random suffixes could do.
	reqSeq int
}

func newBatchFixture(t *testing.T) *batchFixture {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	workspace := "batch-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	return &batchFixture{st: st, ctx: ctx, workspace: workspace, now: time.Now().UTC().Truncate(time.Second), kinds: map[string]string{}}
}

func (f *batchFixture) task(t *testing.T, name string, state core.TaskState, gate core.GateKind, dependencies ...string) core.Task {
	t.Helper()
	// A sequence keeps IDs unique across hundreds of tasks in one store,
	// where random task IDs could collide.
	f.seq++
	id := fmt.Sprintf("%s-%04d", core.NewTaskID(), f.seq)
	task := core.Task{ID: id, Workspace: f.workspace, Title: name + " " + id, Body: "body", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, GateKind: gate, NextStage: core.StageImplement, CreatedAt: f.now, MergeApproval: state == core.TaskApproved}
	if err := f.st.CreateTaskWithDependencies(f.ctx, task, dependencies); err != nil {
		t.Fatal(err)
	}
	return task
}

func (f *batchFixture) order(t *testing.T, task core.Task, stage core.Stage, attempt int, mutate func(*core.WorkOrder)) core.WorkOrder {
	t.Helper()
	id := fmt.Sprintf("%s-%s-%d", task.ID, stage, attempt)
	if err := f.st.CreateJob(f.ctx, core.Job{ID: id, TaskID: task.ID, Stage: stage, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: stage, State: core.WorkOrderQueued, QueueEnteredAt: f.now, QueueDeadline: f.now.Add(time.Hour)}
	if mutate != nil {
		mutate(&order)
	}
	if err := storetest.CreateWorkOrder(f.ctx, f.st, order); err != nil {
		t.Fatal(err)
	}
	return order
}

func (f *batchFixture) event(t *testing.T, taskID, kind string, at time.Time, payload json.RawMessage) {
	t.Helper()
	if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: taskID, Kind: kind, ActorRole: core.ActorSystem, At: at, Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

// history appends unrelated and superseded history; long multiplies it.
func (f *batchFixture) history(t *testing.T, taskID string, long bool) {
	t.Helper()
	n := 2
	if long {
		n = 120
	}
	at := f.now.Add(-24 * time.Hour)
	for i := 0; i < n; i++ {
		at = at.Add(time.Second)
		f.event(t, taskID, "task.state_changed", at, core.JSONPayload(map[string]any{"from": "queued", "to": "running"}))
		f.event(t, taskID, "dispatch.reconciled", at, core.JSONPayload(map[string]any{"note": "unrelated"}))
		f.event(t, taskID, "pull_request.opened", at, core.JSONPayload(map[string]any{"number": 900 + i}))
	}
}

// add builds one copy of every exceptional row, with short or long history.
func (f *batchFixture) add(t *testing.T, long bool) {
	t.Helper()
	confirmedRequirement := func(title string) string {
		f.reqSeq++
		id := fmt.Sprintf("req-batch-%04d", f.reqSeq)
		title += " " + id
		_, version, err := f.st.CreateRequirement(f.ctx, core.Requirement{ID: id, Title: title}, core.RequirementVersion{Content: "# " + title, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The batch reads " + title + "."}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.st.ConfirmRequirementVersion(f.ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
		return id
	}

	parked := f.task(t, "parked", core.TaskParked, "")
	f.history(t, parked.ID, long)
	f.event(t, parked.ID, "task.state_changed", f.now.Add(-time.Hour), core.JSONPayload(map[string]any{"command": "triage.park"}))
	f.event(t, parked.ID, "task.state_changed", f.now.Add(-time.Minute), json.RawMessage(`{"command":`))
	f.event(t, parked.ID, "task.state_changed", f.now.Add(-time.Minute), core.JSONPayload(map[string]any{"command": 7}))
	f.kinds[parked.ID] = nextaction.KindParked

	conflict := f.task(t, "conflict", core.TaskApproved, "")
	f.history(t, conflict.ID, long)
	episode := core.JSONPayload(map[string]any{"approved_head": "a", "new_head": "b"})
	failed := core.JSONPayload(map[string]any{"approved_head": "a", "new_head": "b", "next_retry_at": f.now.Add(time.Hour)})
	f.event(t, conflict.ID, "merge.blocked", f.now.Add(-50*time.Minute), episode)
	f.event(t, conflict.ID, "merge.conflict_dispatch_failed", f.now.Add(-49*time.Minute), failed)
	f.event(t, conflict.ID, "merge.conflict_cleared", f.now.Add(-48*time.Minute), core.JSONPayload(map[string]any{}))
	f.event(t, conflict.ID, "merge.blocked", f.now.Add(-40*time.Minute), episode)
	for i := 0; i < 3; i++ {
		f.event(t, conflict.ID, "merge.conflict_dispatch_failed", f.now.Add(-30*time.Minute), failed)
	}
	f.kinds[conflict.ID] = nextaction.KindMergeConflict

	plan := f.task(t, "plan", core.TaskAwaiting, core.GateKindPlanApproval)
	f.history(t, plan.ID, long)
	for i := 0; i < 2; i++ {
		if _, err := f.st.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: plan.ID, Content: "plan", Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{})}); err != nil {
			t.Fatal(err)
		}
	}
	f.kinds[plan.ID] = nextaction.KindPlanApproval

	waiting := f.task(t, "claim wait", core.TaskRunning, "")
	f.history(t, waiting.ID, long)
	f.order(t, waiting, core.StageVerify, 1, nil)
	served := confirmedRequirement("claim wait")
	if _, err := f.st.ProposeRequirementVersion(f.ctx, core.RequirementVersion{RequirementID: served, Content: "# Claim wait v2", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The batch waits."}}, Origin: core.RequirementOriginImplementation, OriginTaskID: waiting.ID}); err != nil {
		t.Fatal(err)
	}
	f.kinds[waiting.ID] = nextaction.KindStalled

	blocker := f.task(t, "blocker", core.TaskRunning, "")
	f.order(t, blocker, core.StageImplement, 1, nil)
	dependent := f.task(t, "dependent", core.TaskQueued, "", blocker.ID)
	f.order(t, dependent, core.StageImplement, 1, nil)
	offRequest := f.task(t, "off-request dependent", core.TaskQueued, "", blocker.ID)
	f.order(t, offRequest, core.StageImplement, 1, nil)
	f.kinds[dependent.ID] = nextaction.KindBlocked
	outside := f.task(t, "outside blocker", core.TaskRunning, "")
	outsideDependent := f.task(t, "outside dependent", core.TaskQueued, "", outside.ID)
	f.order(t, outsideDependent, core.StageImplement, 1, nil)
	f.kinds[outsideDependent.ID] = nextaction.KindBlocked
	closedBlocker := f.task(t, "closed blocker", core.TaskQueued, "")
	stranded := f.task(t, "stranded", core.TaskQueued, "", closedBlocker.ID)
	f.order(t, stranded, core.StageImplement, 1, nil)
	if _, err := taskops.New(f.st).Perform(f.ctx, closedBlocker.ID, taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}

	cited := confirmedRequirement("cited")
	checkpoint := f.task(t, "checkpoint", core.TaskRunning, "")
	f.history(t, checkpoint.ID, long)
	f.event(t, checkpoint.ID, store.TaskContextDesignAdded, f.now.Add(-time.Hour), core.JSONPayload(map[string]any{"id": "design-batch-missing", "version": 1}))
	f.order(t, checkpoint, core.StageImplement, 1, func(order *core.WorkOrder) {
		order.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Confirm the cited requirement.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: cited, CitedVersion: 1}, {DocumentID: "design-batch-missing", CitedVersion: 1}}}
	})
	// The citation's pending revisions come from an operator and from
	// another task, never from the checkpoint task itself: the projection
	// still presents them.
	for i, version := range []core.RequirementVersion{
		{Content: "# Cited operator revision", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The operator revises the cited requirement."}}, Origin: core.RequirementOriginOperator},
		{Content: "# Cited other-task revision", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Another task revises the cited requirement."}}, Origin: core.RequirementOriginImplementation, OriginTaskID: waiting.ID},
	} {
		version.RequirementID = cited
		if _, err := f.st.ProposeRequirementVersion(f.ctx, version); err != nil {
			t.Fatalf("cited revision %d: %v", i, err)
		}
	}
	f.kinds[checkpoint.ID] = nextaction.KindAgentQuestion

	disposition := f.task(t, "disposition", core.TaskRunning, "")
	f.history(t, disposition.ID, long)
	f.order(t, disposition, core.StageVerify, 1, func(order *core.WorkOrder) {
		// A sealed operator_action_required release leaves the verify order
		// queued, released, and retry-suppressed at its checkpoint.
		order.LastAttemptID, order.LastAttemptOutcome = "attempt-"+disposition.ID, core.WorkOrderOutcomeReleased
		order.RetrySuppressed, order.RetrySuppressionReason = true, core.WorkOrderReleaseReasonOperatorCheckpointReached
		order.Checkpoint = &core.WorkOrderCheckpoint{Verification: &core.WorkOrderVerificationCheckpoint{ContextID: "context-" + disposition.ID, HeadSHA: "head", Reason: "unresolved", RequiredAction: "dispose", OperationIDs: []string{"operation-" + disposition.ID}}}
	})
	f.kinds[disposition.ID] = nextaction.KindVerificationDisposition

	for _, task := range []core.Task{parked, conflict, plan, waiting, blocker, dependent, outsideDependent, stranded, checkpoint, disposition} {
		stored, err := f.st.GetTask(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.requested = append(f.requested, stored)
	}
}

func (f *batchFixture) openTasks(t *testing.T) []core.Task {
	t.Helper()
	open, err := f.st.ListTasksFiltered(f.ctx, store.TaskFilter{States: []core.TaskState{core.TaskClaiming, core.TaskQueued, core.TaskRunning, core.TaskAwaiting, core.TaskApproved, core.TaskParked}})
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// fullHistory is the oracle's store: the previous full-history fold.
func (f *batchFixture) fullHistory() store.Store { return fullHistoryStore{f.st} }

// oracle projects the batch through the previous full-history fold, the
// previous whole-workspace open-task dependency read, and the previous
// global pending-proposal queue.
func (f *batchFixture) oracle(t *testing.T) map[string]nextaction.NextAction {
	t.Helper()
	global, err := f.st.ListPendingProposals(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := store.ReadNextActions(f.ctx, f.fullHistory(), f.requested, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities, OpenTasksLoaded: true, OpenTasks: f.openTasks(t), ProposalsLoaded: true, Proposals: global})
	if err != nil {
		t.Fatal(err)
	}
	return want
}

func TestReadNextActionsStoreCallsDoNotGrowWithTasksOrHistory(t *testing.T) {
	var baseline map[string]int
	for _, copies := range []int{1, 4, 16} {
		for _, long := range []bool{false, true} {
			t.Run(fmt.Sprintf("copies=%d long=%t", copies, long), func(t *testing.T) {
				f := newBatchFixture(t)
				for i := 0; i < copies; i++ {
					f.add(t, long)
				}
				counter := newCountingStore(f.st)
				got, err := store.ReadNextActions(f.ctx, counter, f.requested, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
				if err != nil {
					t.Fatal(err)
				}
				calls := counter.reset()
				for id, kind := range f.kinds {
					if got[id].Kind != kind {
						t.Fatalf("task %s kind=%s want %s", id, got[id].Kind, kind)
					}
				}
				for name, n := range calls {
					if n > maxBatchCalls(name) {
						t.Fatalf("%s called %d times, want at most %d: %v", name, n, maxBatchCalls(name), calls)
					}
				}
				for _, name := range perTaskReads {
					if calls[name] != 0 {
						t.Fatalf("per-task read %s issued: %v", name, calls)
					}
				}
				if calls["ListTasksFiltered"] != 0 {
					t.Fatalf("dependency view listed workspace tasks: %v", calls)
				}
				if baseline == nil {
					baseline = calls
				} else if !maps.Equal(calls, baseline) {
					t.Fatalf("store calls grew: %v, baseline %v", calls, baseline)
				}
			})
		}
	}
	for _, name := range []string{"ListNextActionHistory", "ListOpenDependents", "ListDocumentHeads", "ListTaskContextDesignPins", "ReadVerificationReviews", "ListTaskHeads"} {
		if baseline[name] != 1 {
			t.Fatalf("fixture did not reach %s: %v", name, baseline)
		}
	}
}

func TestBatchedProjectionMatchesFullHistoryOracle(t *testing.T) {
	f := newBatchFixture(t)
	f.add(t, true)
	f.add(t, false)
	got, err := store.ReadNextActions(f.ctx, f.st, f.requested, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	want := f.oracle(t)
	if len(got) != len(f.requested) {
		t.Fatalf("projected %d tasks, want %d", len(got), len(f.requested))
	}
	for _, task := range f.requested {
		if !reflect.DeepEqual(got[task.ID], want[task.ID]) {
			gotJSON, _ := json.Marshal(got[task.ID])
			wantJSON, _ := json.Marshal(want[task.ID])
			t.Fatalf("task %s batched=%s\noracle=%s", task.ID, gotJSON, wantJSON)
		}
		one, err := store.ReadNextAction(f.ctx, f.st, task.ID, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(one, want[task.ID]) {
			t.Fatalf("task %s single=%+v oracle=%+v", task.ID, one, want[task.ID])
		}
	}
	for id, kind := range f.kinds {
		action := got[id]
		switch kind {
		case nextaction.KindParked:
			if action.Details.ReasonCode != "triage.park" {
				t.Fatalf("parked reason=%q", action.Details.ReasonCode)
			}
		case nextaction.KindVerificationDisposition:
			if len(action.Details.Refusals) == 0 && len(action.Details.Dispositions) == 0 {
				t.Fatalf("disposition carries neither a set nor a refusal: %+v", action.Details)
			}
		case nextaction.KindBlocked:
			if len(action.BlockedBy) != 1 {
				t.Fatalf("dependent blocked_by=%+v", action.BlockedBy)
			}
		}
	}
}

func TestCountOperatorAttentionStoreCallsDoNotGrowWithTasks(t *testing.T) {
	var baseline map[string]int
	for _, copies := range []int{1, 4, 16} {
		f := newBatchFixture(t)
		for i := 0; i < copies; i++ {
			f.add(t, copies == 16)
		}
		counter := newCountingStore(f.st)
		total, err := store.CountOperatorAttention(f.ctx, counter)
		if err != nil {
			t.Fatal(err)
		}
		calls := counter.reset()
		open := f.openTasks(t)
		global, err := f.st.ListPendingProposals(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		full, err := store.ReadNextActions(f.ctx, fullHistoryStore{f.st}, open, store.NextActionOptions{OpenTasksLoaded: true, OpenTasks: open, ProposalsLoaded: true, Proposals: global})
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		for _, task := range open {
			if store.TaskIsInboxDecision(full[task.ID]) {
				want++
			}
		}
		if total != want || want == 0 {
			t.Fatalf("copies=%d attention=%d want %d", copies, total, want)
		}
		if calls["ListTasksFilteredWithoutBody"] != 1 || calls["ListTasksFiltered"] != 0 || calls["ReadVerificationReviews"] != 0 || calls["ListOpenDependents"] != 0 {
			t.Fatalf("copies=%d calls=%v", copies, calls)
		}
		for name, n := range calls {
			if n > maxBatchCalls(name) || slices.Contains(perTaskReads, name) {
				t.Fatalf("copies=%d %s called %d times: %v", copies, name, n, calls)
			}
		}
		if baseline == nil {
			baseline = calls
		} else if !maps.Equal(calls, baseline) {
			t.Fatalf("copies=%d store calls grew: %v, baseline %v", copies, calls, baseline)
		}
	}
}

func TestSingleTaskDependencyReadLoadsOnlyNeighborhood(t *testing.T) {
	f := newBatchFixture(t)
	f.add(t, false)
	unrelated := f.task(t, "unrelated", core.TaskQueued, "")
	f.order(t, unrelated, core.StageImplement, 1, nil)
	var blocker, dependent core.Task
	for _, task := range f.requested {
		switch {
		case strings.HasPrefix(task.Title, "dependent "):
			dependent = task
		case strings.HasPrefix(task.Title, "blocker "):
			blocker = task
		}
	}
	counter := newCountingStore(f.st)
	action, err := store.ReadNextAction(f.ctx, counter, blocker.ID, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	want := f.oracle(t)[blocker.ID]
	if !reflect.DeepEqual(action, want) {
		t.Fatalf("single blocker=%+v oracle=%+v", action, want)
	}
	if len(action.Blocks) != 2 {
		t.Fatalf("blocker blocks=%+v, want the requested dependent and the off-request one", action.Blocks)
	}
	if counter.calls["ListTasksFiltered"] != 0 {
		t.Fatalf("single-task read listed workspace tasks: %v", counter.calls)
	}
	for _, name := range []string{"ListOpenDependents", "ListDependencyBlockers", "ListWorkOrdersForTasks", "ListTaskHeads"} {
		for _, ids := range counter.args[name] {
			if slices.Contains(ids, unrelated.ID) {
				t.Fatalf("%s read the unrelated task: %v", name, counter.args)
			}
		}
	}
	read := map[string]bool{}
	for _, ids := range counter.args["ListWorkOrdersForTasks"] {
		for _, id := range ids {
			read[id] = true
		}
	}
	if !read[dependent.ID] {
		t.Fatalf("dependent orders were not read: %v", counter.args["ListWorkOrdersForTasks"])
	}
	single, err := store.ReadNextAction(f.ctx, newCountingStore(f.st), dependent.ID, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(single, f.oracle(t)[dependent.ID]) || len(single.BlockedBy) != 1 || single.BlockedBy[0].TaskID != blocker.ID {
		t.Fatalf("single dependent=%+v", single)
	}
}

func taskIDs(tasks []core.Task) []string {
	out := make([]string, 0, len(tasks))
	for _, task := range tasks {
		out = append(out, task.ID)
	}
	sort.Strings(out)
	return out
}

// previousMergeConflictFold is the merge-conflict fold the assembler applied
// to the full history before the bounded summary.
func previousMergeConflictFold(events []core.Event, orders []core.WorkOrder) nextaction.MergeConflict {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "merge.blocked" {
			continue
		}
		var heads struct {
			ApprovedHead string `json:"approved_head"`
			NewHead      string `json:"new_head"`
		}
		if json.Unmarshal(events[i].Payload, &heads) != nil {
			return nextaction.MergeConflict{}
		}
		state := store.MergeConflictDispatchState(events, heads.ApprovedHead, heads.NewHead, orders)
		return nextaction.MergeConflict{Open: true, Exhausted: state.Exhausted || state.Failures >= 3, NextRetryAt: state.NextRetryAt}
	}
	return nextaction.MergeConflict{}
}

func TestMergeConflictHistoryMatchesFullFold(t *testing.T) {
	base := time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
	orders := []core.WorkOrder{
		{ID: "fix-terminal", State: core.WorkOrderCancelled},
		{ID: "fix-released", State: core.WorkOrderQueued, LastAttemptOutcome: core.WorkOrderOutcomeReleased},
		{ID: "fix-live", State: core.WorkOrderClaimed},
		{ID: "fix-early", State: core.WorkOrderStale},
	}
	blocked := func(approved, fresh string) string {
		return fmt.Sprintf(`{"approved_head":%q,"new_head":%q}`, approved, fresh)
	}
	dispatched := func(order string) string {
		return fmt.Sprintf(`{"approved_head":"a","new_head":"b","work_order_id":%q}`, order)
	}
	failed := func(retry string) string {
		return `{"approved_head":"a","new_head":"b","next_retry_at":` + retry + `}`
	}
	type step struct{ kind, payload string }
	cases := map[string][]step{
		"no block":            {{"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)}},
		"undecodable latest":  {{"merge.blocked", blocked("a", "b")}, {"merge.blocked", `{"approved_head":5}`}},
		"array block":         {{"merge.blocked", `[1]`}},
		"null heads":          {{"merge.blocked", `null`}, {"merge.conflict_dispatch_failed", `{}`}, {"merge.conflict_dispatch_failed", `null`}, {"merge.conflict_dispatch_failed", `{"new_head":null}`}},
		"three failures":      {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)}, {"merge.conflict_dispatch_failed", failed(`null`)}, {"merge.conflict_dispatch_failed", failed(`"2026-01-02T00:00:00Z"`)}},
		"undecodable retries": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_failed", failed(`"tomorrow"`)}, {"merge.conflict_dispatch_failed", failed(`5`)}, {"merge.conflict_dispatch_failed", failed(`"2026-13-01T00:00:00Z"`)}},
		"dispatch clears retry": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)},
			{"merge.conflict_fix_dispatched", dispatched("fix-live")}},
		"retry after dispatch": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_fix_dispatched", dispatched("fix-live")},
			{"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)}},
		"terminal orders across episodes": {{"merge.conflict_fix_dispatched", dispatched("fix-early")}, {"merge.blocked", blocked("a", "b")},
			{"merge.conflict_fix_dispatched", dispatched("fix-terminal")}, {"merge.conflict_cleared", `{}`}, {"merge.conflict_fix_dispatched", dispatched("fix-early")},
			{"merge.blocked", blocked("x", "b")}, {"merge.conflict_fix_dispatched", dispatched("fix-early")},
			{"merge.blocked", blocked("a", "b")}, {"merge.conflict_fix_dispatched", dispatched("fix-released")}, {"merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":5}`},
			{"merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"c","work_order_id":"fix-early"}`}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)}},
		"cleared latest": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_fix_dispatched", dispatched("fix-terminal")},
			{"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)}, {"merge.conflict_dispatch_exhausted", blocked("a", "b")}, {"merge.conflict_cleared", `{}`}},
		"exhausted episode": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_exhausted", blocked("a", "b")}, {"merge.conflict_recovery_blocked", blocked("a", "b")}},
		"other heads only":  {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_exhausted", blocked("a", "c")}, {"merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"c","next_retry_at":"2026-01-01T00:00:00Z"}`}},
		"lenient retry forms": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T1:00:00Z"`)},
			{"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00,5+24:60"`)}, {"merge.conflict_dispatch_failed", failed(`"0000-02-29T00:00:00.123456789012345678901234567890Z"`)}},
		"rejected retry forms": {{"merge.blocked", blocked("a", "b")}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00Z"`)},
			{"merge.conflict_dispatch_failed", failed(`"1900-02-29T00:00:00Z"`)}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00+25:00"`)},
			{"merge.conflict_dispatch_failed", failed(`"2026-01-01T00:00:00+24:61"`)}, {"merge.conflict_dispatch_failed", failed(`"2026-01-01T24:00:00Z"`)},
			{"merge.conflict_dispatch_failed", failed(`"` + strings.Repeat("9", 4096) + `"`)}},
		"repeated dispatches and failures": func() []step {
			var out []step
			for _, s := range repeatedEpisodeSteps(40) {
				out = append(out, step(s))
			}
			return out
		}(),
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			var events []core.Event
			for i, s := range steps {
				// Pairs share a timestamp, so (at, id) order decides.
				events = append(events, core.Event{ID: int64(i + 1), TaskID: "task", Kind: s.kind, At: base.Add(time.Duration(i/2) * time.Second), Payload: json.RawMessage(s.payload)})
			}
			summary := store.SummarizeMergeConflict(events, orders)
			got, want := store.MergeConflictFromHistory(summary, orders), previousMergeConflictFold(events, orders)
			if !sameConflict(got, want) {
				t.Fatalf("summary %+v folds to %+v, previous fold %+v", summary, got, want)
			}
		})
	}
	// The fixtures reach every outcome the fold distinguishes.
	outcomes := map[string]bool{}
	for _, steps := range cases {
		var events []core.Event
		for i, s := range steps {
			events = append(events, core.Event{ID: int64(i + 1), Kind: s.kind, At: base, Payload: json.RawMessage(s.payload)})
		}
		result := previousMergeConflictFold(events, orders)
		outcomes[fmt.Sprintf("open=%t exhausted=%t retry=%t", result.Open, result.Exhausted, !result.NextRetryAt.IsZero())] = true
	}
	for _, want := range []string{"open=false exhausted=false retry=false", "open=true exhausted=true retry=true", "open=true exhausted=false retry=true", "open=true exhausted=false retry=false", "open=true exhausted=true retry=false"} {
		if !outcomes[want] {
			t.Fatalf("fixtures never reach %s: %v", want, outcomes)
		}
	}
}

// sameConflict compares merge-conflict results by instant, because each
// decode of an offset time builds its own fixed zone.
func sameConflict(a, b nextaction.MergeConflict) bool {
	return a.Open == b.Open && a.Exhausted == b.Exhausted && a.NextRetryAt.Equal(b.NextRetryAt)
}

// repeatedEpisodeSteps grows dispatches and accepted, null, missing, and large
// invalid failures inside one uncleared episode, ending on a dispatch and then
// one accepted failure.
func repeatedEpisodeSteps(rounds int) []struct{ kind, payload string } {
	steps := []struct{ kind, payload string }{{"merge.blocked", `{"approved_head":"a","new_head":"b"}`}}
	for i := 0; i < rounds; i++ {
		steps = append(steps,
			struct{ kind, payload string }{"merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"fix-live"}`},
			struct{ kind, payload string }{"merge.conflict_dispatch_failed", fmt.Sprintf(`{"approved_head":"a","new_head":"b","next_retry_at":"2026-01-%02dT00:00:00Z"}`, i%28+1)},
			struct{ kind, payload string }{"merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"` + strings.Repeat("x", 2048) + `"}`},
			struct{ kind, payload string }{"merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":null}`},
			struct{ kind, payload string }{"merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b"}`},
		)
	}
	return append(steps,
		struct{ kind, payload string }{"merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"fix-terminal"}`},
		struct{ kind, payload string }{"merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"2026-03-01T00:00:00.5+01:00"}`})
}

// TestReadNextActionForTaskMatchesReadNextAction projects every fixture task
// through the preloaded entry point and through ReadNextAction with equal
// options (component-work-orders, Next action, Preloaded single-task entry
// point).
func TestReadNextActionForTaskMatchesReadNextAction(t *testing.T) {
	f := newBatchFixture(t)
	f.add(t, true)
	f.add(t, false)
	opts := store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities}
	for _, task := range f.requested {
		reference := newCountingStore(f.st)
		want, err := store.ReadNextAction(f.ctx, reference, task.ID, opts)
		if err != nil {
			t.Fatal(err)
		}
		referenceCalls := reference.reset()
		stored, err := f.st.GetTask(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		orders, err := f.st.ListTaskWorkOrders(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := range orders {
			orders[i].ServedRequirementSnapshot, orders[i].GovernanceSnapshot = nil, nil
		}
		preloaded := newCountingStore(f.st)
		got, err := store.ReadNextActionForTask(f.ctx, preloaded, stored, orders, opts)
		if err != nil {
			t.Fatal(err)
		}
		calls := preloaded.reset()
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		if string(gotJSON) != string(wantJSON) || !reflect.DeepEqual(nextaction.CompactFrom(got), nextaction.CompactFrom(want)) {
			t.Fatalf("task %s preloaded=%s\nread=%s", task.ID, gotJSON, wantJSON)
		}
		// The preloaded read drops exactly the task read and the order read.
		referenceCalls["GetTask"]--
		referenceCalls["ListWorkOrdersForTasks"]--
		for name, n := range referenceCalls {
			if n == 0 {
				delete(referenceCalls, name)
			}
		}
		if !maps.Equal(calls, referenceCalls) {
			t.Fatalf("task %s preloaded calls %v, want %v", task.ID, calls, referenceCalls)
		}
	}
	// A loaded empty order slice is a selection, never a reason to read.
	empty := f.requested[0]
	counter := newCountingStore(f.st)
	if _, err := store.ReadNextActionForTask(f.ctx, counter, empty, nil, opts); err != nil {
		t.Fatal(err)
	}
	if calls := counter.reset(); calls["ListWorkOrdersForTasks"] != 0 || calls["GetTask"] != 0 {
		t.Fatalf("empty preloaded orders read again: %v", calls)
	}
}

// failingProposalStore fails the cited-document proposal read.
type failingProposalStore struct{ store.Store }

func (failingProposalStore) ListPendingProposalsForDocuments(context.Context, []string) ([]core.PendingProposal, error) {
	return nil, fmt.Errorf("proposal read failed")
}

func TestReadNextActionsReadsOnlyCitedProposalsAndMatchesGlobalOracle(t *testing.T) {
	f := newBatchFixture(t)
	f.add(t, false)
	opts := store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities}
	// The oracle is the previous behavior: the whole workspace queue.
	global, err := f.st.ListPendingProposals(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	oracleOpts := opts
	oracleOpts.ProposalsLoaded, oracleOpts.Proposals = true, global
	want, err := store.ReadNextActions(f.ctx, f.fullHistory(), f.requested, oracleOpts)
	if err != nil {
		t.Fatal(err)
	}
	counter := newCountingStore(fullHistoryStore{f.st})
	got, err := store.ReadNextActions(f.ctx, counter, f.requested, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cited-document proposals changed actions: got %#v, want %#v", got, want)
	}
	// The checkpoint task presents the cited requirement's operator and
	// other-task revisions; unrelated pending proposals stay unread.
	presented := 0
	for id, kind := range f.kinds {
		if kind != nextaction.KindAgentQuestion {
			continue
		}
		details := got[id].Details.PendingProposals
		if len(details) != 2 || details[0].Tier != "requirement" || details[1].Tier != "requirement" || details[0].ID != details[1].ID {
			t.Fatalf("task %s pending proposals=%+v, want the cited requirement's two other-origin revisions", id, details)
		}
		presented++
	}
	if presented != 1 {
		t.Fatalf("agent questions presented=%d, want 1", presented)
	}
	selections := counter.args["ListPendingProposalsForDocuments"]
	if len(selections) != 1 || len(selections[0]) != 2 || !slices.Contains(selections[0], "design-batch-missing") || !slices.IsSorted(selections[0]) {
		t.Fatalf("cited proposal selections=%v, want one sorted selection of the two cited documents", selections)
	}
	if len(global) <= 2 {
		t.Fatalf("fixture must hold unrelated pending proposals, global=%d", len(global))
	}
	if calls := counter.reset(); calls["ListPendingProposals"] != 0 {
		t.Fatalf("task-only read selected the global queue: %v", calls)
	}

	// Loaded proposals, including a loaded empty selection, are never read
	// again.
	loaded := opts
	loaded.ProposalsLoaded, loaded.Proposals = true, global
	if _, err := store.ReadNextActions(f.ctx, counter, f.requested, loaded); err != nil {
		t.Fatal(err)
	}
	loaded.Proposals = nil
	if _, err := store.ReadNextActions(f.ctx, counter, f.requested, loaded); err != nil {
		t.Fatal(err)
	}
	if calls := counter.reset(); calls["ListPendingProposals"] != 0 || calls["ListPendingProposalsForDocuments"] != 0 {
		t.Fatalf("loaded proposals read again: %v", calls)
	}

	// A batch without a citation, and an empty batch, read nothing.
	var uncited []core.Task
	for _, task := range f.requested {
		if f.kinds[task.ID] != nextaction.KindAgentQuestion {
			uncited = append(uncited, task)
		}
	}
	if _, err := store.ReadNextActions(f.ctx, counter, uncited, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadNextActions(f.ctx, counter, nil, opts); err != nil {
		t.Fatal(err)
	}
	if calls := counter.reset(); calls["ListPendingProposals"] != 0 || calls["ListPendingProposalsForDocuments"] != 0 {
		t.Fatalf("uncited or empty batch read proposals: %v", calls)
	}

	// A failed proposal read fails the whole read.
	if _, err := store.ReadNextActions(f.ctx, failingProposalStore{f.st}, f.requested, opts); err == nil {
		t.Fatal("failed proposal read returned no error")
	}

	// No task above cites a decision, so none of those reads selected one.
	if _, err := store.ReadNextActions(f.ctx, counter, f.requested, opts); err != nil {
		t.Fatal(err)
	}
	if calls := counter.reset(); calls["ListCitedDecisions"] != 0 || calls["ListDocumentHeads"] != 1 {
		t.Fatalf("batch without a decision citation: %v, want its document read and no decision read", calls)
	}

	// Two tasks that cite decisions share one sorted selection, and each reads
	// the proposals of its own cited decision only (DEC-199).
	human := store.WithActor(f.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	propose := func(supersedes string) string {
		t.Helper()
		decision, err := f.st.ProposeDecision(human, core.Decision{Statement: "Batch decision.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		if err != nil {
			t.Fatal(err)
		}
		return decision.ID
	}
	confirm := func(supersedes string) string {
		t.Helper()
		id := propose(supersedes)
		if _, err := f.st.ConfirmDecision(human, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	replaced, waiting := confirm(""), confirm("")
	proposal, successor := propose(waiting), confirm(replaced)
	batch := slices.Clone(f.requested)
	cite := func(name string, citations ...core.WorkOrderAuthorityConflictCitation) string {
		t.Helper()
		task := f.task(t, name, core.TaskRunning, "")
		f.order(t, task, core.StageImplement, 1, func(order *core.WorkOrder) {
			order.State, order.LastAttemptOutcome = core.WorkOrderQueued, core.WorkOrderOutcomeReleased
			order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Replace the cited decision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: citations}
		})
		stored, err := f.st.GetTask(f.ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		batch = append(batch, stored)
		return task.ID
	}
	answeredTask := cite("cites a replaced decision", core.WorkOrderAuthorityConflictCitation{DocumentID: replaced}, core.WorkOrderAuthorityConflictCitation{DocumentID: replaced})
	waitingTask := cite("cites a decision with a proposal", core.WorkOrderAuthorityConflictCitation{DocumentID: waiting}, core.WorkOrderAuthorityConflictCitation{DocumentID: replaced})
	cited, err := store.ReadNextActions(f.ctx, counter, batch, opts)
	if err != nil {
		t.Fatal(err)
	}
	if selections := counter.args["ListCitedDecisions"]; len(selections) != 1 || !slices.Equal(selections[0], []string{replaced, waiting}) {
		t.Fatalf("cited decision selections=%v, want one of %s and %s", selections, replaced, waiting)
	}
	counter.reset()
	if details := cited[answeredTask].Details; len(details.PendingProposals) != 0 || len(details.Citations) != 2 || details.Citations[0].ConfirmedSuccessorID != successor {
		t.Fatalf("answered task details=%+v, want %s by %s", details, replaced, successor)
	}
	if details := cited[waitingTask].Details; len(details.PendingProposals) != 1 || details.PendingProposals[0].ID != proposal || details.PendingProposals[0].Supersedes != waiting {
		t.Fatalf("waiting task details=%+v, want the proposal %s", details, proposal)
	}
	// A caller's shared read is used as given, and a failed read fails the
	// whole read.
	decisions, err := f.st.ListCitedDecisions(f.ctx, []string{replaced, waiting})
	if err != nil {
		t.Fatal(err)
	}
	shared := opts
	shared.CitedDecisionsLoaded, shared.CitedDecisions = true, decisions
	if got, err := store.ReadNextActions(f.ctx, counter, batch, shared); err != nil || !reflect.DeepEqual(got, cited) {
		t.Fatalf("shared decisions changed the actions (%v)", err)
	}
	if calls := counter.reset(); calls["ListCitedDecisions"] != 0 {
		t.Fatalf("shared decisions read again: %v", calls)
	}
	if got, err := store.ReadNextActions(f.ctx, failingDecisionStore{f.st}, batch, opts); err == nil || got != nil {
		t.Fatalf("failed decision read = %v, %v; want no actions and an error", got, err)
	}
}

// failingDecisionStore fails the cited-decision read.
type failingDecisionStore struct{ store.Store }

func (failingDecisionStore) ListCitedDecisions(context.Context, []string) (map[string]core.Decision, error) {
	return nil, fmt.Errorf("decision read failed")
}

// Only enforcing tasks at a review-sourced bounce limit cost the two agent
// review reads, one of each for the whole batch. A failed read fails the
// projection and the route's predicate instead of offering Approve, and a
// compact read, which states no choice, issues neither.
func TestAgentReviewReadsAreBatchedAndNeverGuessed(t *testing.T) {
	f := newBatchFixture(t)
	enforce := &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
	add := func(name string, policy *riskpolicy.Policy, gate core.GateKind, source string) string {
		f.seq++
		id := fmt.Sprintf("%s-%04d", name, f.seq)
		task := core.Task{ID: id, Workspace: f.workspace, Title: id, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskAwaiting, GateKind: gate, ReviewedHeadSHA: "head", CreatedAt: f.now, SetupContract: config.PolicyContract{Risk: policy}}
		if err := f.st.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		f.event(t, id, "pipeline.bounce_limit", f.now, core.JSONPayload(map[string]any{"source": source, "window": 3}))
		f.requested = append(f.requested, task)
		return id
	}
	var want []string
	for range 5 {
		want = append(want, add("limit", enforce, core.GateKindReviewBounceLimit, core.ReviewOutputInvalidSource))
	}
	add("record", &riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}, core.GateKindReviewBounceLimit, core.ReviewOutputInvalidSource)
	add("none", nil, core.GateKindReviewBounceLimit, core.ReviewOutputInvalidSource)
	add("planning", enforce, core.GateKindReviewBounceLimit, "spec.output_invalid")
	add("failure", enforce, core.GateKindJobFailure, "")

	counter := newCountingStore(f.st)
	got, err := store.ReadNextActions(f.ctx, counter, f.requested, store.NextActionOptions{Now: f.now, Capabilities: batchCapabilities})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ListAgentReviewEvidence", "ListRiskRatingsForTasks"} {
		if !reflect.DeepEqual(counter.args[name], [][]string{want}) {
			t.Fatalf("%s selections=%v, want one of %v", name, counter.args[name], want)
		}
	}
	for _, id := range want {
		if refusals := got[id].Details.Refusals; len(refusals) != 1 || refusals[0].Code != core.AgentApprovalNeededCode {
			t.Fatalf("task %s refusals=%+v", id, refusals)
		}
	}
	counter.reset()
	if _, err = store.ReadNextActions(f.ctx, counter, f.requested, store.NextActionOptions{Now: f.now, CompactOnly: true}); err != nil {
		t.Fatal(err)
	}
	if calls := counter.reset(); calls["ListAgentReviewEvidence"] != 0 || calls["ListRiskRatingsForTasks"] != 0 {
		t.Fatalf("a compact read counted agent reviews: %v", calls)
	}
	counter.evidenceErr = errors.New("evidence unread")
	if _, err = store.ReadNextActions(f.ctx, counter, f.requested, store.NextActionOptions{Now: f.now}); !errors.Is(err, counter.evidenceErr) {
		t.Fatalf("projection err=%v, want the read's error", err)
	}
	if err = store.ApproveRefusal(f.ctx, counter, f.requested[0]); !errors.Is(err, counter.evidenceErr) {
		t.Fatalf("route err=%v, want the read's error", err)
	}
}
