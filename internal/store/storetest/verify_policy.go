package storetest

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// DEC-43 / component-task-lifecycle: the same policy handoff and claim lifecycle runs against all
// stores. ChangeTaskPolicyCommand is policy-only: it refuses a request without
// a policy, ignores caller-supplied execution setups and order plans, and
// leaves the task's legacy setup name untouched (DEC-56).
func runVerifyPolicy(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "submitted-head", CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	task.SetupName = "legacy-setup"
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}}
	requireOK(t, st.CreateTask(ctx, task))
	enabled := true
	request := store.SetupChangeRequest{TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "enable verification", Policy: &store.TaskPolicyChange{VerifyStage: &enabled, StageTimeouts: map[string]string{"verify": "45m"}}}
	change := func(r store.SetupChangeRequest) (store.SetupChangeResult, error) {
		return taskops.ExecuteSetupChange(ctx, st, task.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, l, r)
		})
	}
	bad := request
	bad.Reason = " "
	if _, err := change(bad); err == nil {
		t.Fatal("policy change accepted blank reason")
	}
	noPolicy := request
	noPolicy.Policy = nil
	if _, err := change(noPolicy); err == nil {
		t.Fatal("policy command accepted a request without a policy")
	}
	if _, err := change(request); err == nil {
		t.Fatal("policy handoff accepted missing source binding")
	}
	source := core.WorkOrder{ID: task.ID + "-review-1", JobID: task.ID + "-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.WorkOrderQueued, BaselineSHA: "submitted-base", HeadSHA: task.ReviewedHeadSHA, ReviewRound: 1, CreatedAt: time.Now().UTC()}
	requireOK(t, st.CreateJob(ctx, core.Job{ID: source.JobID, TaskID: task.ID, Stage: source.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, source))
	ambiguous := source
	ambiguous.ID, ambiguous.JobID = task.ID+"-review-2", task.ID+"-review-2"
	ambiguous.ReviewRound, ambiguous.BaselineSHA = 2, "conflicting-base"
	requireOK(t, st.CreateJob(ctx, core.Job{ID: ambiguous.JobID, TaskID: task.ID, Stage: ambiguous.Stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(ctx, st, ambiguous))
	if _, err := change(request); err == nil {
		t.Fatal("policy handoff accepted conflicting source bindings")
	}
	// Preserve the queue timestamps populated by the persistence boundary.
	ambiguous, err := st.GetWorkOrder(ctx, ambiguous.ID)
	requireOK(t, err)
	ambiguous.State = core.WorkOrderCancelled
	requireOK(t, UpdateWorkOrder(ctx, st, ambiguous, core.WorkOrderCmdCancel))
	// A caller-supplied execution setup or order plan never reaches the store's
	// derived plan; the replay identity covers only the policy inputs.
	smuggled := request
	smuggled.Setup = config.PolicyContract{MaxBounces: 9, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}, {}}}}
	smuggled.NextStage = core.StageImplement
	smuggled.SupersedeWorkOrderIDs = []string{ambiguous.ID}
	smuggled.NewJobs = []core.Job{{ID: task.ID + "-smuggled", TaskID: task.ID, Stage: core.StageReview}}
	smuggled.NewWorkOrders = []core.WorkOrder{{ID: task.ID + "-smuggled", TaskID: task.ID, JobID: task.ID + "-smuggled", Stage: core.StageReview}}
	result, err := change(smuggled)
	requireOK(t, err)
	if !result.Task.SetupContract.VerifyStage || result.Task.NextStage != core.StageVerify || len(result.CreatedWorkOrders) != 1 {
		t.Fatalf("policy result: %+v", result)
	}
	// Durable backends store only the policy subset of the contract, so the
	// legacy setup name, seat count, and bounce limit are the comparable fields.
	if result.Task.SetupName != "legacy-setup" || result.Task.SetupContract.MaxBounces != 3 || len(result.Task.SetupContract.Review.Seats) != 1 || len(result.RetainedWorkOrders) != 0 {
		t.Fatalf("policy change reassigned the execution setup: %+v", result.Task)
	}
	stored, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if stored.SetupName != "legacy-setup" || stored.SetupContract.MaxBounces != 3 || len(stored.SetupContract.Review.Seats) != 1 || !stored.SetupContract.VerifyStage || stored.SetupContract.StageTimeouts.Verify != "45m" {
		t.Fatalf("stored policy: name=%q contract=%+v", stored.SetupName, stored.SetupContract)
	}
	if _, err := st.GetWorkOrder(ctx, task.ID+"-smuggled"); err == nil {
		t.Fatal("caller-supplied order plan was persisted")
	}
	verify, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
	requireOK(t, err)
	if verify.ID != task.ID+"-verify-1" || verify.HeadSHA != "submitted-head" || verify.BaselineSHA != "submitted-base" || verify.ReviewSeat != 0 || verify.ExecutionTimeoutText != "45m" {
		t.Fatalf("verify handoff: %+v", verify)
	}
	before, err := st.ListEvents(ctx, task.ID)
	requireOK(t, err)
	replay, err := change(request)
	requireOK(t, err)
	if len(replay.CreatedWorkOrders) != 1 || replay.CreatedWorkOrders[0] != verify.ID {
		t.Fatal("replay changed result")
	}
	after, err := st.ListEvents(ctx, task.ID)
	requireOK(t, err)
	if len(before) != len(after) {
		t.Fatal("replay appended events")
	}
	foreignActor := store.WithActor(ctx, store.Actor{ID: "different-operator", Role: core.ActorHuman})
	_, actorErr := taskops.ExecuteSetupChange(foreignActor, st, task.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
		return st.ChangeTaskPolicyCommand(foreignActor, l, request)
	})
	if actorErr == nil {
		t.Fatal("policy replay accepted a different actor")
	}
	conflict := request
	conflict.Reason = "different reason"
	if _, err := change(conflict); err == nil {
		t.Fatal("changed replay accepted")
	}
	found := false
	for _, e := range after {
		if e.Kind == "task.setup.changed" {
			var p struct {
				Reason string `json:"reason"`
			}
			requireOK(t, json.Unmarshal(e.Payload, &p))
			found = p.Reason == request.Reason
		}
	}
	if !found {
		t.Fatal("policy reason missing from audit")
	}
	claimed, err := ClaimWorkOrder(ctx, st, verify.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "verify-session", ClientToken: "verify-token", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	if claimed.Stage != core.StageVerify || claimed.State != core.WorkOrderClaimed {
		t.Fatal("verify claim failed")
	}
	disabled := false
	next := store.SetupChangeRequest{TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "disable verification", Policy: &store.TaskPolicyChange{VerifyStage: &disabled}}
	if _, err := change(next); err == nil {
		t.Fatal("policy changed during verify claim")
	}
	renewed, err := RenewWorkerClaim(ctx, st, verify.ID, "worker", "verify-session", 2*time.Minute)
	requireOK(t, err)
	if renewed.AttemptID != claimed.AttemptID {
		t.Fatal("renewal changed attempt")
	}
	_, err = ReleaseWorkerClaim(ctx, st, verify.ID, "worker", core.WorkOrderRelease{SessionID: "verify-session", Reason: "fixture", Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	result, err = change(next)
	requireOK(t, err)
	if result.Task.NextStage != core.StageReview || len(result.CreatedWorkOrders) != 1 {
		t.Fatalf("disabled handoff: %+v", result)
	}
	review, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
	requireOK(t, err)
	if review.HeadSHA != source.HeadSHA || review.BaselineSHA != source.BaselineSHA {
		t.Fatalf("disable lost binding: %+v", review)
	}
	retired, err := st.GetWorkOrder(ctx, verify.ID)
	requireOK(t, err)
	if retired.State != core.WorkOrderCancelled {
		t.Fatal("obsolete verify order still claimable")
	}
	request.RequestID = core.NewTaskID()
	result, err = change(request)
	requireOK(t, err)
	second, err := ClaimWorkOrder(ctx, st, result.CreatedWorkOrders[0], core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "verify-session-2", ClientToken: "verify-token-2", Lease: time.Minute})
	requireOK(t, err)
	if second.HeadSHA != source.HeadSHA || second.BaselineSHA != source.BaselineSHA {
		t.Fatalf("re-enable lost binding: %+v", second)
	}
	second.State = core.WorkOrderCompleted
	requireOK(t, UpdateWorkOrder(ctx, st, second, core.WorkOrderCmdSubmitVerification))
	completed, err := st.GetWorkOrder(ctx, second.ID)
	requireOK(t, err)
	if core.VerifyReviewReady(result.Task, []core.WorkOrder{completed}) {
		t.Fatal("unsealed completed verify unlocked review")
	}
	result.Task.ReviewedHeadSHA = "different-head"
	if core.VerifyReviewReady(result.Task, []core.WorkOrder{completed}) {
		t.Fatal("completed verify unlocked a different head")
	}
}

func runVerifyAdmission(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x, core.StageVerify)
	claim := core.WorkOrderClaim{ClaimantID: "verify-worker", SessionID: "verify-admission", ClientToken: "verify-admission", Lease: time.Minute}
	var err error
	dependency := newAggregateTask(t, x)
	_, err = st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: dependency.ID, Reason: "verify dependency", RequestID: core.NewTaskID()})
	requireOK(t, err)
	if _, err = ClaimWorkOrder(ctx, st, order.ID, claim); err == nil {
		t.Fatal("blocked verify was claimed")
	}
	blocked, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	if blocked.QueueBlockedAt.IsZero() {
		t.Fatal("verify queue clock did not pause")
	}
	// A dependency closed without merging must surface on both activity reads,
	// including the queued verify order's blocker and claimability projection.
	//
	// The closing write's own result names the dependent it marked
	// unsatisfiable, with the ID of the marker event it stored, through the
	// write-scoped collector (feature-email-and-operator-notifications,
	// Change, hook row; component-operator-notifications invariant 14).
	closeCtx, closed := store.WithOccurrenceCollector(ctx)
	_, err = taskops.New(st).Cancel(closeCtx, core.Intervention{TaskID: dependency.ID, Action: core.InterventionCancel, ReasonCode: "operator_cancel", Comment: "verify dependency closed without merging"})
	requireOK(t, err)
	requireDependencyOutcome(t, x, closed, order.TaskID)
	// A repeated close of the same blocker fails or marks nothing again, and a
	// failed write and an unrelated close expose no dependent.
	repeatCtx, repeated := store.WithOccurrenceCollector(ctx)
	_, _ = taskops.New(st).Cancel(repeatCtx, core.Intervention{TaskID: dependency.ID, Action: core.InterventionCancel, ReasonCode: "operator_cancel", Comment: "close again"})
	failedCtx, failed := store.WithOccurrenceCollector(ctx)
	if _, err = taskops.New(st).Cancel(failedCtx, core.Intervention{TaskID: "missing-" + core.NewTaskID(), Action: core.InterventionCancel, ReasonCode: "operator_cancel", Comment: "no such task"}); err == nil {
		t.Fatal("cancel of a missing task succeeded")
	}
	unrelatedCtx, unrelated := store.WithOccurrenceCollector(ctx)
	_, err = taskops.New(st).Cancel(unrelatedCtx, core.Intervention{TaskID: newAggregateTask(t, x).ID, Action: core.InterventionCancel, ReasonCode: "operator_cancel", Comment: "no dependents"})
	requireOK(t, err)
	for label, collector := range map[string]*store.OccurrenceCollector{"repeated close": repeated, "failed close": failed, "unrelated close": unrelated} {
		for _, event := range collector.Events() {
			if event.Kind == "task.dependency_unsatisfiable" {
				t.Fatalf("%s exposed a dependent marked unsatisfiable", label)
			}
		}
	}
	for _, scoped := range []bool{false, true} {
		var markers []store.ActivityMarker
		if scoped {
			markers, err = st.ListActivityMarkersForTasks(ctx, []string{order.TaskID})
		} else {
			markers, err = st.ListActivityMarkers(ctx)
		}
		requireOK(t, err)
		var stalled *store.StalledState
		for _, marker := range markers {
			if marker.TaskID == order.TaskID {
				stalled = marker.Stalled
			}
		}
		if stalled == nil || !stalled.Needed || !stalled.UnsatisfiableEdge || len(stalled.BlockingTaskIDs) != 1 || stalled.BlockingTaskIDs[0] != dependency.ID {
			t.Fatalf("scoped=%t: verify activity lost terminal dependency: %+v", scoped, stalled)
		}
		projected := stalled.WorkOrder
		if projected.ID != order.ID || projected.Stage != core.StageVerify || projected.State != core.WorkOrderQueued || projected.Claimable || len(projected.BlockingTaskIDs) != 1 || projected.BlockingTaskIDs[0] != dependency.ID {
			t.Fatalf("scoped=%t: blocked verify activity order: %+v", scoped, projected)
		}
	}
	_, err = st.RemoveTaskDependency(ctx, store.DependencyRemovalRequest{TaskID: order.TaskID, DependsOnTaskID: dependency.ID, Reason: "remove dependency", RequestID: core.NewTaskID()})
	requireOK(t, err)
	resumed, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	if !resumed.QueueBlockedAt.IsZero() || resumed.QueueDeadline.Before(order.QueueDeadline) {
		t.Fatal("verify queue clock did not resume")
	}
	document, proposal, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "verify-" + core.NewTaskID(), Title: "Verify proposal", Category: "Architecture"}, core.SystemDesignVersion{Content: designProposalContent("verify"), Origin: core.SystemDesignOriginImplementation, OriginTaskID: order.TaskID})
	requireOK(t, err)
	// A pending proposal holds no verify claim (req-260810-23b69f REQ-3).
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	_, err = ClaimWorkOrder(ctx, st, order.ID, claim)
	if err == nil {
		t.Fatal("verify admitted a concurrent claim")
	}
	// The live lease refusal is one shared refusal on every backend: its
	// code, message, unchanged text, and the task status read with the real
	// IDs, never the holder's session or token. It wraps the earlier text
	// (req-refusal-next-step AC-1.1, AC-1.3, AC-1.5; feature-refusal-next-step
	// change 1).
	var live *core.Refusal
	if !errors.As(err, &live) || live.Code != store.WorkOrderAlreadyClaimedCode || err.Error() != "Work order "+order.ID+" already has a live claim." ||
		live.Unchanged != "The current agent keeps the lease." || live.NextStep == nil || *live.NextStep != *store.TaskStatusStep(order.TaskID) ||
		live.NextStep.Command != "conveyor task status "+order.TaskID || errors.Unwrap(err) == nil || errors.Unwrap(err).Error() != "work order "+order.ID+" is already claimed" {
		t.Fatalf("live claim refusal: %#v", err)
	}
	text := live.Body().ToolText("")
	if strings.Contains(text, claimed.SessionID) || strings.Contains(text, claim.ClientToken) {
		t.Fatalf("live claim refusal disclosed the holder: %q", text)
	}
	_, _, err = st.ConfirmSystemDesignVersion(ctx, document.ID, proposal.Version)
	requireOK(t, err)
	claimed.State = core.WorkOrderCancelled
	requireOK(t, UpdateWorkOrder(ctx, st, claimed, core.WorkOrderCmdCancel))
	t.Run("FrozenPolicyOverrides", func(t *testing.T) { runFrozenPolicyOverrides(t, x) })
}

func runVerifyPolicyStranded(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	// waiting names a verify order nobody claimed that waited past its stored
	// queue deadline. The clock leaves it queued, so it behaves as the queued
	// order. These cases replace the retired stale cases, in which the clock
	// marked it stale, recover accepted it, and disabling verification
	// retired it (component-work-orders invariant 5; DEC-117(2)).
	const waiting = core.WorkOrderState("waiting")
	newStranded := func(state core.WorkOrderState) (core.Task, core.WorkOrder) {
		t.Helper()
		task := core.Task{
			ID: core.NewTaskID(), Workspace: x.Workspace, Repo: "conveyor", State: core.TaskRunning,
			NextStage: core.StageReview, ReviewedHeadSHA: "submitted-head", CreatedAt: time.Now().UTC(),
		}
		task.Branch = "conveyor/task-" + task.ID
		task.SetupContract = config.PolicyContract{
			VerifyStage:   false,
			Review:        config.ReviewPanel{Seats: []config.ReviewSeat{{}}},
			StageTimeouts: config.PolicyStageTimeouts{Review: "1h", Verify: "30m"},
		}
		requireOK(t, st.CreateTask(ctx, task))
		source := core.WorkOrder{
			ID: task.ID + "-review-1", JobID: task.ID + "-review-1", TaskID: task.ID, Stage: core.StageReview,
			State: core.WorkOrderQueued, BaselineSHA: "submitted-base", HeadSHA: task.ReviewedHeadSHA, ReviewRound: 1,
			CreatedAt: time.Now().UTC(),
		}
		requireOK(t, st.CreateJob(ctx, core.Job{ID: source.JobID, TaskID: task.ID, Stage: source.Stage, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, source))
		enabled := true
		result, err := taskops.ExecuteSetupChange(ctx, st, task.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, l, store.SetupChangeRequest{
				TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "enable verification",
				Policy: &store.TaskPolicyChange{VerifyStage: &enabled},
			})
		})
		requireOK(t, err)
		verify, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
		requireOK(t, err)
		switch state {
		case waiting:
			_, err = taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdTimeout, func(lease taskops.TaskLease) (int, error) {
				return st.ApplyWorkOrderClock(ctx, lease, task.ID, verify.QueueDeadline.Add(time.Second))
			})
			requireOK(t, err)
			verify, err = st.GetWorkOrder(ctx, verify.ID)
			requireOK(t, err)
			if verify.State != core.WorkOrderQueued || !verify.Claimable {
				t.Fatalf("waiting verify state=%s claimable=%t, want queued and claimable", verify.State, verify.Claimable)
			}
		case core.WorkOrderTimedOut:
			verify = timeoutQueuedOrder(t, x, verify)
		}
		return result.Task, verify
	}
	for _, state := range []core.WorkOrderState{core.WorkOrderQueued, waiting} {
		t.Run("enable_"+string(state)+"_claimable", func(t *testing.T) {
			task, verify := newStranded(state)
			if _, err := ClaimWorkOrder(ctx, st, verify.ID, core.WorkOrderClaim{
				SessionID: "stranded-claim-" + string(state), ClientToken: "stranded-claim-" + string(state), ClaimantID: core.TaskRunClaimantID("worker"), Lease: time.Minute,
			}); err != nil {
				t.Fatalf("%s verify after enable: %v task=%+v", state, err, task)
			}
		})
	}
	for _, state := range []core.WorkOrderState{core.WorkOrderTimedOut} {
		t.Run("enable_"+string(state)+"_recoverable", func(t *testing.T) {
			_, verify := newStranded(state)
			recovered, err := RecoverWorkOrder(ctx, st, verify.ID, "stranded-recover-"+verify.ID, time.Hour)
			requireOK(t, err)
			if _, err = ClaimWorkOrder(ctx, st, recovered.ID, core.WorkOrderClaim{
				SessionID: "stranded-" + string(state), ClientToken: "stranded-" + string(state),
				ClaimantID: core.TaskRunClaimantID("worker"), Lease: time.Minute,
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, state := range []core.WorkOrderState{core.WorkOrderQueued, waiting, core.WorkOrderTimedOut} {
		t.Run("disable_"+string(state), func(t *testing.T) {
			task, verify := newStranded(state)
			disabled := false
			result, err := taskops.ExecuteSetupChange(ctx, st, task.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
				return st.ChangeTaskPolicyCommand(ctx, l, store.SetupChangeRequest{
					TaskID: task.ID, RequestID: core.NewTaskID(), Reason: "disable verification",
					Policy: &store.TaskPolicyChange{VerifyStage: &disabled},
				})
			})
			requireOK(t, err)
			if result.Task.NextStage != core.StageReview || len(result.CreatedWorkOrders) != 1 {
				t.Fatalf("disable result=%+v", result)
			}
			events, err := st.ListEvents(ctx, task.ID)
			requireOK(t, err)
			var decided, changed, retired, cancelled bool
			for _, event := range events {
				switch event.Kind {
				case "pipeline.transition_decided":
					decided = true
				case "task.setup.changed":
					changed = true
				case "work_order.retired":
					if event.JobID == verify.JobID {
						retired = true
					}
				case "work_order.cancelled":
					if event.JobID == verify.JobID {
						cancelled = true
					}
				}
			}
			if !decided || !changed {
				t.Fatal("disable missing transition or setup event")
			}
			if retired || !cancelled {
				t.Fatalf("%s verify retired=%t cancelled=%t, want cancelled", state, retired, cancelled)
			}
			review, err := st.GetWorkOrder(ctx, result.CreatedWorkOrders[0])
			requireOK(t, err)
			if _, err = ClaimWorkOrder(ctx, st, review.ID, core.WorkOrderClaim{
				SessionID: "review-" + string(state), ClientToken: "review-" + string(state),
				ClaimantID: core.TaskRunClaimantID("worker"), Lease: time.Minute,
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// requireDependencyOutcome checks that a closing write's collector holds
// exactly one task.dependency_unsatisfiable event, for the dependent, whose ID
// and actor match the marker stored on the dependent.
func requireDependencyOutcome(t *testing.T, x Fixture, collector *store.OccurrenceCollector, dependentID string) {
	t.Helper()
	var marked []store.CommittedTaskEvent
	for _, event := range collector.Events() {
		if event.Kind == "task.dependency_unsatisfiable" {
			marked = append(marked, event)
		}
	}
	if len(marked) != 1 || marked[0].TaskID != dependentID || marked[0].ID == 0 {
		t.Fatalf("closing write exposed %d dependents marked unsatisfiable, want the one dependent", len(marked))
	}
	events, err := x.Backend.ListEvents(x.Context, dependentID)
	requireOK(t, err)
	for _, event := range events {
		if event.Kind == "task.dependency_unsatisfiable" {
			if event.ID != marked[0].ID || event.ActorID != marked[0].ActorID {
				t.Fatalf("exposed marker id or actor differs from the stored marker")
			}
			return
		}
	}
	t.Fatal("the dependent has no stored marker")
}

func runFrozenPolicyOverrides(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := core.Task{
		ID:            core.NewTaskID(),
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		SetupContract: config.PolicyContract{MaxBounces: 3, RefreshReview: config.RefreshReviewDelta, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}},
		CreatedAt:     time.Now().UTC(),
	}
	task.Branch = "conveyor/task-" + task.ID
	requireOK(t, st.CreateTask(ctx, task))

	maxBounces := 6
	refresh := string(config.RefreshReviewFull)
	minSeats := 3
	reqID := core.NewTaskID()
	req := store.SetupChangeRequest{
		TaskID:    task.ID,
		RequestID: reqID,
		Reason:    "conformance override",
		Policy: &store.TaskPolicyChange{
			MaxBounces:     &maxBounces,
			RefreshReview:  &refresh,
			ReviewMinSeats: &minSeats,
		},
	}
	apply := func(r store.SetupChangeRequest) (store.SetupChangeResult, error) {
		return taskops.ExecuteSetupChange(ctx, st, task.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, l, r)
		})
	}
	_, err := apply(req)
	requireOK(t, err)
	stored, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if stored.SetupContract.MaxBounces != 6 || stored.SetupContract.RefreshReview != config.RefreshReviewFull || len(stored.SetupContract.Review.Seats) != 3 {
		t.Fatalf("stored.SetupContract = %+v, want max_bounces=6 refresh_review=full seats=3", stored.SetupContract)
	}
	replayed, err := apply(req)
	requireOK(t, err)
	if replayed.Task.SetupContract.MaxBounces != 6 || replayed.Task.SetupContract.RefreshReview != config.RefreshReviewFull || len(replayed.Task.SetupContract.Review.Seats) != 3 {
		t.Fatalf("replayed.Task.SetupContract = %+v, want max_bounces=6 refresh_review=full seats=3", replayed.Task.SetupContract)
	}
	conflictBounces := 7
	conflict := req
	conflict.Policy = &store.TaskPolicyChange{MaxBounces: &conflictBounces}
	if _, err := apply(conflict); err == nil {
		t.Fatal("conflicting policy override replay succeeded, want error")
	}

	// (a) Verify task.setup.changed audit record carries reason, previous_setup, and new_setup.
	events, err := st.ListCompactEvents(ctx, task.ID)
	requireOK(t, err)
	var setupEvent *core.Event
	for i := range events {
		if events[i].Kind == "task.setup.changed" {
			setupEvent = &events[i]
		}
	}
	if setupEvent == nil {
		t.Fatal("expected task.setup.changed event")
	}
	var audit struct {
		Reason        string                `json:"reason"`
		PreviousSetup config.PolicyContract `json:"previous_setup"`
		NewSetup      config.PolicyContract `json:"new_setup"`
	}
	requireOK(t, json.Unmarshal(setupEvent.Payload, &audit))
	if audit.Reason != "conformance override" ||
		audit.PreviousSetup.MaxBounces != 3 || audit.PreviousSetup.RefreshReview != config.RefreshReviewDelta || len(audit.PreviousSetup.Review.Seats) != 1 ||
		audit.NewSetup.MaxBounces != 6 || audit.NewSetup.RefreshReview != config.RefreshReviewFull || len(audit.NewSetup.Review.Seats) != 3 {
		t.Fatalf("unexpected task.setup.changed audit payload: %+v", audit)
	}

	// (b) Overrides while an order is claimed and a review round is open must
	// succeed without mutating in-flight work, and subsequent behavior uses the new values.
	inFlight := core.Task{
		ID:            core.NewTaskID(),
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		SetupContract: config.PolicyContract{MaxBounces: 1, RefreshReview: config.RefreshReviewDelta, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}},
		CreatedAt:     time.Now().UTC(),
	}
	inFlight.Branch = "conveyor/task-" + inFlight.ID
	requireOK(t, st.CreateTask(ctx, inFlight))
	// Record 1 prior bounce so MaxBounces=1 would hit the bounce limit on the next bounce.
	bounceJobID := inFlight.ID + "-review-0-seat-1"
	requireOK(t, st.CreateJob(ctx, core.Job{ID: bounceJobID, TaskID: inFlight.ID, Stage: core.StageReview, State: core.JobDone}))
	requireOK(t, st.AppendEvent(ctx, core.Event{
		TaskID:    inFlight.ID,
		JobID:     bounceJobID,
		Kind:      "pipeline.bounced",
		ActorID:   "review:round:0",
		ActorRole: core.ActorAgent,
		Payload:   core.JSONPayload(map[string]any{"from": "review", "to": "implement", "count": 1}),
		At:        time.Now().UTC(),
	}))

	seat1ID := inFlight.ID + "-review-1-seat-1"
	requireOK(t, st.CreateJob(ctx, core.Job{ID: seat1ID, TaskID: inFlight.ID, Stage: core.StageReview, State: core.JobPending}))
	requireOK(t, For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: seat1ID, TaskID: inFlight.ID, JobID: seat1ID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1}))
	_, err = For(st).ClaimWorkOrder(ctx, seat1ID, core.WorkOrderClaim{SessionID: "reviewer", ClientToken: "tok", ClaimantID: core.TaskRunClaimantID("usr-rev"), OwnerUserID: "usr-rev", Lease: time.Minute})
	requireOK(t, err)

	newBounces := 3
	newRefresh := string(config.RefreshReviewFull)
	newSeats := 3
	_, err = taskops.ExecuteSetupChange(ctx, st, inFlight.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
		return st.ChangeTaskPolicyCommand(ctx, l, store.SetupChangeRequest{
			TaskID:    inFlight.ID,
			RequestID: core.NewTaskID(),
			Reason:    "override during open round",
			Policy:    &store.TaskPolicyChange{MaxBounces: &newBounces, RefreshReview: &newRefresh, ReviewMinSeats: &newSeats},
		})
	})
	requireOK(t, err)

	orders, err := st.ListTaskWorkOrders(ctx, inFlight.ID)
	requireOK(t, err)
	if len(orders) != 1 || orders[0].ID != seat1ID || orders[0].State != core.WorkOrderClaimed {
		t.Fatalf("in-flight claimed review order mutated: %+v", orders)
	}

	// (c1) Next bounce check uses the new max_bounces=3 (does not hit awaiting_human bounce limit).
	inFlightUpdated, err := st.GetTask(ctx, inFlight.ID)
	requireOK(t, err)
	if inFlightUpdated.SetupContract.MaxBounces != 3 {
		t.Fatalf("expected updated max_bounces=3, got %d", inFlightUpdated.SetupContract.MaxBounces)
	}
	_, err = taskops.New(st).Perform(ctx, inFlight.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	requireOK(t, err)
	userCtx := store.WithActor(ctx, core.Actor{ID: "usr-reviewer", Role: core.ActorUser})
	bounced, err := taskops.New(st).RequestChanges(userCtx, taskops.RequestChanges{TaskID: inFlight.ID, JobID: seat1ID, Feedback: "second bounce", MaxBounces: inFlightUpdated.SetupContract.MaxBounces})
	requireOK(t, err)
	if bounced.State != core.TaskQueued {
		t.Fatalf("expected second bounce under max_bounces=3 to return to queued, got %s", bounced.State)
	}

	// (c2) Next review round (round 2) uses the new review_min_seats=3.
	inFlightEvents, err := st.ListCompactEvents(ctx, inFlight.ID)
	requireOK(t, err)
	inFlightRecords, err := st.ListReviewRoundSeats(ctx, inFlight.ID)
	requireOK(t, err)
	min := store.ReviewSeatMinimum(inFlightUpdated.SetupContract, 1)
	round2 := store.ResolveReviewRoundSeats(store.ReviewRoundSeatInputsFor(min, 2, orders, inFlightEvents, inFlightRecords, nil))
	if round2.SeatCount != 3 || round2.Source != store.ReviewSeatSourceMinimum {
		t.Fatalf("round 2 resolution = %+v, want seat_count=3 source=minimum", round2)
	}

	// (d) Overriding review_min_seats on an in-flight review round that already
	// has a submitted verdict succeeds and preserves the submitted verdict.
	withVerdict := core.Task{
		ID:            core.NewTaskID(),
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		SetupContract: config.PolicyContract{MaxBounces: 3, RefreshReview: config.RefreshReviewDelta, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 2)}, StageTimeouts: config.PolicyStageTimeouts{Review: "1h"}},
		CreatedAt:     time.Now().UTC(),
	}
	requireOK(t, st.CreateTask(ctx, withVerdict))
	verdictSeat1ID := withVerdict.ID + "-review-1-seat-1"
	verdictSeat2ID := withVerdict.ID + "-review-1-seat-2"
	for i, seatID := range []string{verdictSeat1ID, verdictSeat2ID} {
		requireOK(t, st.CreateJob(ctx, core.Job{ID: seatID, TaskID: withVerdict.ID, Stage: core.StageReview, State: core.JobPending}))
		requireOK(t, For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: seatID, TaskID: withVerdict.ID, JobID: seatID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: i + 1}))
	}
	_, err = For(st).ClaimWorkOrder(ctx, verdictSeat1ID, core.WorkOrderClaim{SessionID: "reviewer-verdict", ClientToken: "tok-verdict", ClaimantID: core.TaskRunClaimantID("usr-rev"), OwnerUserID: "usr-rev", Lease: time.Minute})
	requireOK(t, err)
	requireOK(t, taskops.New(st).AcceptReviewDecision(ctx, core.ReviewDecision{
		TaskID:            withVerdict.ID,
		JobID:             verdictSeat1ID,
		ReviewWorkOrderID: verdictSeat1ID,
		ReviewRound:       1,
		ReviewSeat:        1,
		ClaimSession:      "reviewer-verdict",
		Verdict:           "approve",
		ReasonCode:        "verified",
		Summary:           "looks good",
		HeadSHA:           "head-sha-1",
		ReviewedCommitSHA: "head-sha-1",
		PolicyVersion:     1,
		MaxBounces:        3,
	}))

	beforeOrders, err := st.ListTaskWorkOrders(ctx, withVerdict.ID)
	requireOK(t, err)
	if len(beforeOrders) != 2 {
		t.Fatalf("expected 2 orders before review_min_seats override, got %+v", beforeOrders)
	}
	beforeByID := map[string]core.WorkOrder{}
	for _, o := range beforeOrders {
		beforeByID[o.ID] = o
	}
	beforeSeat1, ok1 := beforeByID[verdictSeat1ID]
	beforeSeat2, ok2 := beforeByID[verdictSeat2ID]
	if !ok1 || !ok2 || beforeSeat1.State != core.WorkOrderCompleted || beforeSeat2.State != core.WorkOrderQueued {
		t.Fatalf("unexpected pre-override order states: %+v", beforeOrders)
	}
	beforeEvents, err := st.ListEvents(ctx, withVerdict.ID)
	requireOK(t, err)
	var beforeAccepted []core.Event
	for _, ev := range beforeEvents {
		if ev.Kind == "review.accepted" {
			beforeAccepted = append(beforeAccepted, ev)
		}
	}
	if len(beforeAccepted) != 1 {
		t.Fatalf("expected 1 review.accepted event before override, got %d", len(beforeAccepted))
	}

	raisedSeats := 3
	_, err = taskops.ExecuteSetupChange(ctx, st, withVerdict.ID, func(l taskops.TaskLease) (store.SetupChangeResult, error) {
		return st.ChangeTaskPolicyCommand(ctx, l, store.SetupChangeRequest{
			TaskID:    withVerdict.ID,
			RequestID: core.NewTaskID(),
			Reason:    "raise seat minimum after submitted verdict",
			Policy:    &store.TaskPolicyChange{ReviewMinSeats: &raisedSeats},
		})
	})
	requireOK(t, err)

	verdictOrders, err := st.ListTaskWorkOrders(ctx, withVerdict.ID)
	requireOK(t, err)
	if len(verdictOrders) != 2 {
		t.Fatalf("expected 2 orders in round 1 after review_min_seats override, got %+v", verdictOrders)
	}
	byID := map[string]core.WorkOrder{}
	for _, o := range verdictOrders {
		byID[o.ID] = o
	}
	if !reflect.DeepEqual(byID[verdictSeat1ID], beforeSeat1) || !reflect.DeepEqual(byID[verdictSeat2ID], beforeSeat2) {
		t.Fatalf("in-flight round orders mutated after review_min_seats override:\nbefore=%+v\nafter=%+v", beforeOrders, verdictOrders)
	}
	afterEvents, err := st.ListEvents(ctx, withVerdict.ID)
	requireOK(t, err)
	var afterAccepted []core.Event
	for _, ev := range afterEvents {
		if ev.Kind == "review.accepted" {
			afterAccepted = append(afterAccepted, ev)
		}
	}
	if !reflect.DeepEqual(afterAccepted, beforeAccepted) {
		t.Fatalf("recorded review.accepted verdict mutated after override:\nbefore=%+v\nafter=%+v", beforeAccepted, afterAccepted)
	}
	withVerdictUpdated, err := st.GetTask(ctx, withVerdict.ID)
	requireOK(t, err)
	if len(withVerdictUpdated.SetupContract.Review.Seats) != 3 {
		t.Fatalf("expected updated review_min_seats=3, got %d", len(withVerdictUpdated.SetupContract.Review.Seats))
	}
}
