package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const lifecycleRulesHead = "lifecycle-rules-head"

// RunLifecycleRules proves on every backend the merge, sweep, review seat,
// risk order, acceptance hold, and review-only policy rules that only
// lifecycle and store code states (component-task-lifecycle;
// component-risk-review).
func RunLifecycleRules(t *testing.T, x Fixture) {
	t.Run("WrongGate", func(t *testing.T) { runLifecycleRulesWrongGate(t, x) })
	t.Run("MergeSweep", func(t *testing.T) { runLifecycleRulesMergeSweep(t, x) })
	t.Run("ParallelSeats", func(t *testing.T) { runLifecycleRulesParallelSeats(t, x) })
	t.Run("RecoveryCodes", runLifecycleRulesRecoveryCodes)
	t.Run("Claims", func(t *testing.T) { runLifecycleRulesClaims(t, x) })
	t.Run("RiskActs", func(t *testing.T) { runLifecycleRulesRiskActs(t, x) })
	t.Run("AuthorHold", func(t *testing.T) { runLifecycleRulesAuthorHold(t, x) })
	t.Run("Policy", func(t *testing.T) { runLifecycleRulesPolicy(t, x) })
}

// lifecycleRulesTask files one running task at the implement stage, changed by
// edit, and returns the stored row.
func lifecycleRulesTask(t *testing.T, x Fixture, edit func(*core.Task)) core.Task {
	t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if edit != nil {
		edit(&task)
	}
	requireOK(t, x.Backend.CreateTask(x.Context, task))
	return lifecycleRulesRead(t, x, id)
}

func lifecycleRulesRead(t *testing.T, x Fixture, id string) core.Task {
	t.Helper()
	task, err := x.Backend.GetTask(x.Context, id)
	requireOK(t, err)
	return task
}

func lifecycleRulesPerform(t *testing.T, x Fixture, id string, command taskops.Command) core.Task {
	t.Helper()
	outcome, err := taskops.New(x.Backend).Perform(x.Context, id, command)
	requireOK(t, err)
	return outcome.Task
}

// lifecycleRulesOrder creates one queued order with its job. ordinal numbers
// the order within its stage, names its review seat, and sets its creation
// time, so a higher ordinal is always the later order.
func lifecycleRulesOrder(t *testing.T, x Fixture, task core.Task, stage core.Stage, ordinal int) core.WorkOrder {
	t.Helper()
	at := task.CreatedAt.Add(time.Duration(ordinal) * time.Second)
	id := fmt.Sprintf("%s-%s-%d", task.ID, stage, ordinal)
	order := core.WorkOrder{ID: id, JobID: id, TaskID: task.ID, Stage: stage, State: core.WorkOrderQueued, CreatedAt: at, QueueEnteredAt: at, QueueDeadline: at.Add(time.Hour)}
	if stage == core.StageReview {
		order.ReviewRound, order.ReviewSeat, order.HeadSHA = 1, ordinal, lifecycleRulesHead
	}
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: id, TaskID: task.ID, Stage: stage, State: core.JobPending}))
	requireOK(t, CreateWorkOrder(x.Context, x.Backend, order))
	return lifecycleRulesReadOrder(t, x, id)
}

func lifecycleRulesReadOrder(t *testing.T, x Fixture, id string) core.WorkOrder {
	t.Helper()
	order, err := x.Backend.GetWorkOrder(x.Context, id)
	requireOK(t, err)
	return order
}

// lifecycleRulesClaim is one person's claim with a session, token, and model
// that no other person shares.
func lifecycleRulesClaim(person string) core.WorkOrderClaim {
	return core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(person), OwnerUserID: person, SessionID: "session-" + person, ClientToken: "token-" + person,
		Agent: "agent-" + person, Model: "model-" + person, Lease: time.Hour, ExecutionTimeout: 2 * time.Hour}
}

// lifecycleRulesSnapshot is everything a refused act must leave as it was.
type lifecycleRulesSnapshot struct {
	Task          core.Task
	Orders        []core.WorkOrder
	Seats         []store.ReviewRoundSeats
	Events        []core.Event
	Interventions []core.Intervention
}

func lifecycleRulesSnap(t *testing.T, x Fixture, id string) lifecycleRulesSnapshot {
	t.Helper()
	snapshot := lifecycleRulesSnapshot{Task: lifecycleRulesRead(t, x, id), Events: mustEvents(t, x.Context, x.Backend, id)}
	var err error
	snapshot.Orders, err = x.Backend.ListTaskWorkOrders(x.Context, id)
	requireOK(t, err)
	snapshot.Seats, err = x.Backend.ListReviewRoundSeats(x.Context, id)
	requireOK(t, err)
	snapshot.Interventions, err = x.Backend.ListInterventions(x.Context, id)
	requireOK(t, err)
	return snapshot
}

func lifecycleRulesEvents(events []core.Event, kindPrefix string) []core.Event {
	var matched []core.Event
	for _, event := range events {
		if strings.HasPrefix(event.Kind, kindPrefix) {
			matched = append(matched, event)
		}
	}
	return matched
}

func lifecycleRulesPayload(t *testing.T, event core.Event) map[string]any {
	t.Helper()
	payload := map[string]any{}
	requireOK(t, json.Unmarshal(event.Payload, &payload))
	return payload
}

// lifecycleRulesMerge is the one-act merge of a task that waits at a gate.
func lifecycleRulesMerge(x Fixture, id string) (core.Task, error) {
	return taskops.New(x.Backend).MergeAtGate(x.Context, core.Intervention{TaskID: id, Action: core.InterventionApprove, ReasonCode: "merge-at-gate"}, lifecycleRulesHead,
		core.Event{TaskID: id, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"head_sha": lifecycleRulesHead})})
}

// runLifecycleRulesWrongGate gives one merge act to three gates. Two refuse it
// and keep the task, its events, and its interventions. The merge approval
// gate takes it and writes all three.
func runLifecycleRulesWrongGate(t *testing.T, x Fixture) {
	for _, row := range []struct {
		gate    core.GateKind
		command core.TaskCommand
		merges  bool
	}{
		{core.GateKindPlanApproval, core.TaskGateSpec, false},
		{core.GateKindReviewBounceLimit, core.TaskStageBounceLimit, false},
		{core.GateKindMergeApproval, core.TaskGateMerge, true},
	} {
		t.Run(string(row.gate), func(t *testing.T) {
			task := lifecycleRulesTask(t, x, nil)
			lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: row.command, RecoveryStage: core.StageImplement, ProjectStages: true})
			before := lifecycleRulesSnap(t, x, task.ID)
			if before.Task.State != core.TaskAwaiting || before.Task.GateKind != row.gate {
				t.Fatalf("fixture waits at %s/%s, want %s", before.Task.State, before.Task.GateKind, row.gate)
			}
			_, err := lifecycleRulesMerge(x, task.ID)
			after := lifecycleRulesSnap(t, x, task.ID)
			if row.merges {
				requireOK(t, err)
				if after.Task.State != core.TaskMerged || len(after.Events) <= len(before.Events) || len(after.Interventions) != len(before.Interventions)+1 {
					t.Fatalf("merge approval gate: got state=%s events %d→%d interventions %d→%d, want merged with new events and one intervention",
						after.Task.State, len(before.Events), len(after.Events), len(before.Interventions), len(after.Interventions))
				}
				return
			}
			var invalid *core.ErrInvalidTransition
			if !errors.As(err, &invalid) || invalid.Command != string(core.TaskInterventionMerge) {
				t.Errorf("wrong gate merged: %s: got err=%v, want an invalid transition", row.gate, err)
			}
			if !reflect.DeepEqual(after, before) {
				t.Errorf("task changed at the wrong gate: %s: got %+v, want %+v", row.gate, after, before)
			}
		})
	}
}

// runLifecycleRulesMergeSweep merges one task on each edge into merged, with a
// claimed order and a proposed context row, and checks every part of the
// terminal sweep.
func runLifecycleRulesMergeSweep(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	type edge struct {
		from    core.TaskState
		command core.TaskCommand
	}
	edges := []edge{
		{core.TaskQueued, core.TaskMergeRecover},
		{core.TaskRunning, core.TaskMergeRecover},
		{core.TaskAwaiting, core.TaskMergeRecover},
		{core.TaskApproved, core.TaskMergeConfirm},
		{core.TaskAwaiting, core.TaskInterventionMerge},
	}
	var found []edge
	for _, from := range core.TaskStates() {
		for _, alternative := range core.TaskTransitionAlternatives(from) {
			if alternative.To == string(core.TaskMerged) {
				found = append(found, edge{from, core.TaskCommand(alternative.Command)})
			}
		}
	}
	for _, into := range found {
		if !slices.Contains(edges, into) {
			t.Errorf("missing merge case: got edge %+v into merged, want only %v", into, edges)
		}
	}
	if len(found) != len(edges) {
		t.Errorf("edges into merged: got %v, want %v", found, edges)
	}

	requirement := outcomeRequirement(t, st, ctx)
	for _, edge := range edges {
		t.Run(string(edge.from)+"/"+string(edge.command), func(t *testing.T) {
			label := string(edge.from) + "+" + string(edge.command)
			task := lifecycleRulesTask(t, x, func(task *core.Task) { task.PolicyVersion = 1 })
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 7, "url": "https://example.test/conveyor/pull/7"})}))
			queued := lifecycleRulesOrder(t, x, task, core.StageImplement, 1)
			_, err := ClaimWorkOrder(ctx, st, queued.ID, lifecycleRulesClaim("usr-sweep"))
			requireOK(t, err)
			switch edge.from {
			case core.TaskQueued:
				lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageImplement, ProjectStages: true})
			case core.TaskAwaiting:
				lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
			case core.TaskApproved:
				lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskReviewAccept, ProjectStages: true})
			}
			_, active, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: requirement,
				Source: core.TaskContextProposalTriage, Justification: "The task may serve this requirement."})
			requireOK(t, err)

			before := lifecycleRulesSnap(t, x, task.ID)
			claimed := lifecycleRulesReadOrder(t, x, queued.ID)
			proposals, err := st.ListTaskContextProposals(ctx, task.ID, "")
			requireOK(t, err)
			_, closeRecorded, err := st.GetPullRequestClose(ctx, task.ID)
			requireOK(t, err)
			if before.Task.State != edge.from || active || len(proposals) != 1 || proposals[0].State != core.TaskContextProposalProposed || closeRecorded {
				t.Fatalf("%s fixture: state=%s active context=%t proposals=%+v pull request close=%t", label, before.Task.State, active, proposals, closeRecorded)
			}
			if job := lifecycleRulesJob(t, x, claimed); job.State != core.JobRunning {
				t.Fatalf("%s fixture: job=%+v, want running", label, job)
			}
			if claimed.State != core.WorkOrderClaimed || claimed.ClaimantID == "" || claimed.SessionID == "" || claimed.AttemptID == "" || claimed.ClientTokenHash == "" || claimed.Agent == "" ||
				claimed.Model == "" || claimed.LeaseExpiresAt.IsZero() || claimed.ExecutionStartedAt.IsZero() || claimed.ExecutionDeadline.IsZero() || claimed.RetrySuppressed {
				t.Fatalf("%s fixture: the claim is not populated: %+v", label, claimed)
			}
			history := lifecycleRulesEvents(before.Events, "pull_request.")
			if len(history) != 1 || len(lifecycleRulesEvents(before.Events, "work_order.cancelled")) != 0 {
				t.Fatalf("%s fixture: pull request history=%+v", label, history)
			}

			if edge.command == core.TaskInterventionMerge {
				_, err = lifecycleRulesMerge(x, task.ID)
				requireOK(t, err)
			} else {
				lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: edge.command})
			}

			after := lifecycleRulesSnap(t, x, task.ID)
			if after.Task.State != core.TaskMerged {
				t.Fatalf("%s: got state %s, want merged", label, after.Task.State)
			}
			order := lifecycleRulesReadOrder(t, x, queued.ID)
			if order.State != core.WorkOrderCancelled {
				t.Fatalf("%s: claimed order survived merge: got %s, want cancelled", label, order.State)
			}
			if order.ClientTokenHash != "" {
				t.Errorf("%s: cancelled order kept token: got %q, want none", label, order.ClientTokenHash)
			}
			if order.ClaimantID+order.SessionID+order.AttemptID+order.Agent+order.Model+order.WorkerID+order.ModelEnforcement != "" {
				t.Errorf("%s: cancelled order kept its claim: got %+v, want no claimant, session, attempt, agent, model, worker, or enforcement", label, order)
			}
			if !order.LeaseExpiresAt.IsZero() {
				t.Errorf("%s: lease survived: got %s, want none", label, order.LeaseExpiresAt)
			}
			if !order.ExecutionStartedAt.IsZero() || !order.ExecutionDeadline.IsZero() {
				t.Errorf("%s: execution window survived: got %s to %s, want none", label, order.ExecutionStartedAt, order.ExecutionDeadline)
			}
			if !order.RetrySuppressed || order.RetrySuppressionReason != "task_terminal" || !order.NextRetryAt.IsZero() {
				t.Errorf("%s: retry not suppressed as task_terminal: got suppressed=%t reason=%q next=%s", label, order.RetrySuppressed, order.RetrySuppressionReason, order.NextRetryAt)
			}
			if job := lifecycleRulesJob(t, x, order); job.State != core.JobFailed {
				t.Errorf("%s: job not failed: got %s, want failed", label, job.State)
			}
			cancelled := lifecycleRulesEvents(after.Events, "work_order.cancelled")
			if len(cancelled) != 1 || cancelled[0].JobID != claimed.JobID {
				t.Fatalf("%s: got cancellation events %+v, want one for job %s", label, cancelled, claimed.JobID)
			}
			want := map[string]any{"id": claimed.ID, "attempt_id": claimed.AttemptID, "session_id": claimed.SessionID, "state": "cancelled", "from": "claimed",
				"command": "order.cancel", "reason": "task_terminal", "task_command": string(edge.command)}
			got := lifecycleRulesPayload(t, cancelled[0])
			for key, value := range want {
				if got[key] != value {
					t.Errorf("%s: cancellation event differs at %s: got %v, want %v", label, key, got[key], value)
				}
			}
			if len(got) != len(want) {
				t.Errorf("%s: got cancellation event %v, want only the keys of %v", label, got, want)
			}
			left, err := st.ListTaskContextProposals(ctx, task.ID, "")
			requireOK(t, err)
			if len(left) != 0 {
				t.Errorf("%s: proposal survived: got %+v, want none", label, left)
			}
			if now := lifecycleRulesEvents(after.Events, "pull_request."); !reflect.DeepEqual(now, history) {
				t.Errorf("%s: pull request history changed: got %+v, want %+v", label, now, history)
			}
			if record, recorded, err := st.GetPullRequestClose(ctx, task.ID); err != nil || recorded {
				t.Errorf("%s: pull request close record changed: got %+v err=%v, want none", label, record, err)
			}
		})
	}

	// The same two reads do report a close that a store call queues.
	t.Run("QueuedCloseControl", func(t *testing.T) {
		task := lifecycleRulesTask(t, x, nil)
		restarted, err := taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: task.ID, RequestID: "lifecycle-rules-" + task.ID, Reason: "close control"})
		requireOK(t, err)
		intent := core.PullRequestClose{WorkspaceID: x.Workspace, TaskID: task.ID, Repository: "example/conveyor", Branch: task.Branch, SuccessorID: restarted.Successor.ID, SuccessorBranch: restarted.Successor.Branch,
			Reason: "close control", RestartingOperatorID: "operator", ForgeAuthorClass: core.ForgeAuthorWorkspace, State: "queued"}
		requireOK(t, st.QueuePullRequestClose(ctx, intent))
		record, recorded, err := st.GetPullRequestClose(ctx, task.ID)
		requireOK(t, err)
		history := lifecycleRulesEvents(mustEvents(t, ctx, st, task.ID), "pull_request.")
		if !recorded || !reflect.DeepEqual(record, intent) || len(history) != 1 || history[0].Kind != "pull_request.close_queued" {
			t.Fatalf("queued close: got record=%+v recorded=%t history=%+v, want %+v and one event", record, recorded, history, intent)
		}
	})
}

func lifecycleRulesJob(t *testing.T, x Fixture, order core.WorkOrder) core.Job {
	t.Helper()
	jobs, err := x.Backend.ListJobs(x.Context, order.TaskID)
	requireOK(t, err)
	for _, job := range jobs {
		if job.ID == order.JobID {
			return job
		}
	}
	t.Fatalf("job %s of order %s is missing", order.JobID, order.ID)
	return core.Job{}
}

// runLifecycleRulesParallelSeats creates two seats of one round one at a time,
// so the second creation retires the older siblings of its stage. Review seats
// are exempt. Implement orders are the control.
func runLifecycleRulesParallelSeats(t *testing.T, x Fixture) {
	for _, row := range []struct {
		stage core.Stage
		older core.WorkOrderState
	}{
		{core.StageReview, core.WorkOrderQueued},
		{core.StageImplement, core.WorkOrderCancelled},
	} {
		t.Run(string(row.stage), func(t *testing.T) {
			task := lifecycleRulesTask(t, x, func(task *core.Task) { task.NextStage = row.stage })
			first := lifecycleRulesOrder(t, x, task, row.stage, 1)
			if first.State != core.WorkOrderQueued {
				t.Fatalf("first %s order=%s, want queued", row.stage, first.State)
			}
			second := lifecycleRulesOrder(t, x, task, row.stage, 2)
			if !second.CreatedAt.After(first.CreatedAt) {
				t.Fatalf("creation times %s and %s do not increase", first.CreatedAt, second.CreatedAt)
			}
			if older := lifecycleRulesReadOrder(t, x, first.ID); older.State != row.older {
				if row.stage == core.StageReview {
					t.Errorf("older seat retired: got %s, want %s", older.State, row.older)
				} else {
					t.Errorf("older %s order: got %s, want %s", row.stage, older.State, row.older)
				}
			}
			if second.State != core.WorkOrderQueued {
				t.Errorf("newer %s order: got %s, want queued", row.stage, second.State)
			}
		})
	}
}

// runLifecycleRulesRecoveryCodes separates supersession from the terminal
// refusal. Only the terminal check exempts an order nobody tried, and only
// supersession exempts review seats and risk orders.
func runLifecycleRulesRecoveryCodes(t *testing.T) {
	at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	order := func(stage core.Stage, ordinal int, outcome string) core.WorkOrder {
		o := core.WorkOrder{ID: fmt.Sprintf("order-%s-%d", stage, ordinal), TaskID: "task", Stage: stage, State: core.WorkOrderQueued, LastAttemptOutcome: outcome, CreatedAt: at.Add(time.Duration(ordinal) * time.Second)}
		if stage == core.StageReview {
			o.ReviewRound, o.ReviewSeat = 1, ordinal
		}
		return o
	}
	code := func(state core.TaskState, target core.WorkOrder, orders ...core.WorkOrder) string {
		return store.RefusalCode(store.WorkOrderRecoveryRefusalFor(core.RecoveryOpRecover, core.Task{ID: "task", State: state, NextStage: core.StageImplement}, target, orders))
	}
	untried, tried := order(core.StageImplement, 1, ""), order(core.StageImplement, 1, core.WorkOrderOutcomeReleased)
	later := order(core.StageImplement, 2, "")
	later.State = core.WorkOrderClaimed

	for _, state := range []core.TaskState{core.TaskRunning, core.TaskApproved, core.TaskMerged, core.TaskClosed} {
		t.Run(string(state), func(t *testing.T) {
			if err := store.WorkOrderRecoveryRefusalFor(core.RecoveryOpRecover, core.Task{ID: "task", State: state, NextStage: core.StageImplement}, untried, []core.WorkOrder{untried}); err != nil {
				t.Errorf("untried implement refused: %s task: got %q (%v), want no refusal", state, store.RefusalCode(err), err)
			}
			if got := code(state, untried, untried, later); got != store.RefusalOrderSuperseded {
				t.Errorf("successor missed: %s task: got %q, want %s", state, got, store.RefusalOrderSuperseded)
			}
			if state == core.TaskRunning {
				return
			}
			if got := code(state, tried, tried); got != store.RefusalTaskTerminal {
				t.Errorf("tried implement of a %s task: got %q, want %s", state, got, store.RefusalTaskTerminal)
			}
		})
	}
	for _, row := range []struct {
		stage core.Stage
		code  string
		fault string
	}{
		{core.StageReview, store.RefusalMergeGateReached, "later seat superseded review"},
		{core.StageRisk, store.RefusalTaskTerminal, "risk peer superseded risk"},
	} {
		t.Run(string(row.stage), func(t *testing.T) {
			target := order(row.stage, 1, core.WorkOrderOutcomeReleased)
			orders := []core.WorkOrder{target, order(row.stage, 2, ""), untried, later}
			if got := code(core.TaskApproved, target, orders...); got != row.code {
				t.Errorf("%s: got %q, want %s", row.fault, got, row.code)
			}
			if got := code(core.TaskApproved, untried, orders...); got != store.RefusalOrderSuperseded {
				t.Errorf("successor missed beside %s orders: got %q, want %s", row.stage, got, store.RefusalOrderSuperseded)
			}
		})
	}
}

// runLifecycleRulesClaims claims two seats of one round at once, and refuses
// the second of two implement orders while the first is claimed.
func runLifecycleRulesClaims(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	t.Run("ReviewSeats", func(t *testing.T) {
		task := lifecycleRulesTask(t, x, func(task *core.Task) { task.NextStage = core.StageReview })
		first, second := lifecycleRulesOrder(t, x, task, core.StageReview, 1), lifecycleRulesOrder(t, x, task, core.StageReview, 2)
		_, err := ClaimWorkOrder(ctx, st, first.ID, lifecycleRulesClaim("usr-seat-1"))
		requireOK(t, err)
		if _, err = ClaimWorkOrder(ctx, st, second.ID, lifecycleRulesClaim("usr-seat-2")); err != nil {
			t.Fatalf("independent seat refused: got %q (%v), want a claim", store.RefusalCode(err), err)
		}
		for id, session := range map[string]string{first.ID: "session-usr-seat-1", second.ID: "session-usr-seat-2"} {
			if order := lifecycleRulesReadOrder(t, x, id); order.State != core.WorkOrderClaimed || order.SessionID != session || !order.LeaseExpiresAt.After(time.Now()) {
				t.Errorf("seat %s: got %s by %q until %s, want a live claim by %s", id, order.State, order.SessionID, order.LeaseExpiresAt, session)
			}
		}
	})
	t.Run("ImplementOrders", func(t *testing.T) {
		task := lifecycleRulesTask(t, x, nil)
		first := lifecycleRulesOrder(t, x, task, core.StageImplement, 1)
		_, err := ClaimWorkOrder(ctx, st, first.ID, lifecycleRulesClaim("usr-implement-1"))
		requireOK(t, err)
		// A merge conflict is the one path that queues an implement order beside
		// a claimed one on every backend.
		id := task.ID + "-implement-conflict-1"
		second, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (store.ConflictFixResult, error) {
			return st.CreateConflictFixCommand(ctx, lease, store.ConflictFixRequest{TaskID: task.ID, Job: core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending},
				WorkOrder:    core.WorkOrder{ID: id, JobID: id, TaskID: task.ID, Stage: core.StageImplement, ReasonCode: "merge-conflict", CreatedAt: first.CreatedAt.Add(time.Second)},
				Intervention: core.Intervention{TaskID: task.ID, Action: core.InterventionRedirect, ReasonCode: "merge-conflict"}})
		})
		requireOK(t, err)
		if second.WorkOrder.ID != id || second.WorkOrder.State != core.WorkOrderQueued {
			t.Fatalf("second implement order: got %+v, want %s queued", second.WorkOrder, id)
		}
		if _, err = ClaimWorkOrder(ctx, st, id, lifecycleRulesClaim("usr-implement-2")); store.RefusalCode(err) != store.RefusalSameStageClaimActive {
			t.Errorf("second implement claim not refused as same-stage active: got %q (%v), want %s", store.RefusalCode(err), err, store.RefusalSameStageClaimActive)
		}
		if order := lifecycleRulesReadOrder(t, x, first.ID); order.State != core.WorkOrderClaimed || order.SessionID != "session-usr-implement-1" {
			t.Errorf("first implement order: got %s by %q, want the first claim", order.State, order.SessionID)
		}
		if order := lifecycleRulesReadOrder(t, x, id); order.State != core.WorkOrderQueued {
			t.Errorf("second implement order: got %s, want queued", order.State)
		}
	})
}

// runLifecycleRulesRiskActs creates and cancels a risk order beside a task
// whose compared fields are all set.
func runLifecycleRulesRiskActs(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	task := lifecycleRulesTask(t, x, func(task *core.Task) {
		task.PolicyVersion, task.PlanState = 1, core.PlanNeeded
		task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}}
	})
	lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskGateMerge, NextStage: core.StageReview, RecoveryStage: core.StageImplement, ProjectStages: true})
	type fields struct {
		State     core.TaskState
		NextStage core.Stage
		GateKind  core.GateKind
		PlanState core.PlanState
	}
	read := func() fields {
		t.Helper()
		current := lifecycleRulesRead(t, x, task.ID)
		return fields{current.State, current.NextStage, current.GateKind, current.PlanState}
	}
	before := read()
	if want := (fields{core.TaskAwaiting, core.StageReview, core.GateKindMergeApproval, core.PlanNeeded}); before != want {
		t.Fatalf("fixture fields=%+v, want %+v", before, want)
	}
	stored := func(id string, want core.WorkOrderState) {
		t.Helper()
		orders, err := st.ListTaskRiskOrders(ctx, task.ID)
		requireOK(t, err)
		if len(orders) != 1 || orders[0].Order.ID != id || orders[0].Order.State != want || orders[0].Subject.PlanVersion != 1 {
			t.Fatalf("stored risk orders=%+v, want %s %s", orders, id, want)
		}
	}
	events := func(kind, id string) int {
		t.Helper()
		count := 0
		for _, event := range lifecycleRulesEvents(mustEvents(t, ctx, st, task.ID), kind) {
			if event.JobID == id {
				count++
			}
		}
		return count
	}

	var changed bool
	order, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (order core.WorkOrder, err error) {
		order, changed, err = st.CreateRiskOrderCommand(ctx, lease, store.RiskOrderCreateRequest{TaskID: task.ID, Subject: core.RiskOrderSubject{PlanVersion: 1}, QueueTimeout: time.Hour})
		return order, err
	})
	requireOK(t, err)
	if !changed || events("work_order.created", order.ID) != 1 {
		t.Fatalf("creation: got changed=%t events=%d, want one new order", changed, events("work_order.created", order.ID))
	}
	stored(order.ID, core.WorkOrderQueued)
	if after := read(); after != before {
		t.Errorf("creation moved task: got %+v, want %+v", after, before)
	}

	before, changed = read(), false
	_, err = taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (cancelled core.WorkOrder, err error) {
		cancelled, changed, err = st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: order.ID, Reason: "lifecycle rules cancel"})
		return cancelled, err
	})
	requireOK(t, err)
	if !changed || events("work_order.cancelled", order.ID) != 1 {
		t.Fatalf("cancellation: got changed=%t events=%d, want one cancelled order", changed, events("work_order.cancelled", order.ID))
	}
	stored(order.ID, core.WorkOrderCancelled)
	if after := read(); after != before {
		t.Errorf("cancellation moved task: got %+v, want %+v", after, before)
	}
}

// runLifecycleRulesAuthorHold approves the same round twice on an enforcing
// workspace. Nothing but the author's place in trusted_authors can require a
// person.
func runLifecycleRulesAuthorHold(t *testing.T, x Fixture) {
	st := x.Backend
	ctx, _ := bootstrapOwner(t, x)
	member := func(name string) core.IdentityUser {
		t.Helper()
		user, err := st.ProvisionIdentityUser(ctx, name+"@example.test", name)
		requireOK(t, err)
		_, err = st.GrantWorkspaceRole(ctx, user.Email, x.Workspace, core.WorkspaceRoleExecutor)
		requireOK(t, err)
		return user
	}
	author, other := member("lifecycle-author"), member("lifecycle-other")
	for _, row := range []struct {
		name    string
		trusted []string
		state   core.TaskState
		gate    core.GateKind
		command core.TaskCommand
		fault   string
	}{
		{"UntrustedAuthor", []string{other.ID}, core.TaskAwaiting, core.GateKindMergeApproval, core.TaskGateMerge, "untrusted approval bypassed merge gate"},
		{"TrustedAuthor", []string{other.ID, author.ID}, core.TaskApproved, "", core.TaskReviewAccept, "trusted approval held"},
	} {
		t.Run(row.name, func(t *testing.T) {
			current, err := st.WorkspaceConfig(ctx)
			requireOK(t, err)
			next := *x.Config
			next.Repos = slices.Clone(x.Config.Repos)
			for i := range next.Repos {
				if next.Repos[i].Name == "conveyor" {
					next.Repos[i].TrustedAuthors = row.trusted
				}
			}
			_, err = st.UpdateWorkspaceConfig(ctx, current.Version, &next)
			requireOK(t, err)

			task := lifecycleRulesTask(t, x, func(task *core.Task) {
				task.PolicyVersion, task.MergeApproval = 1, false
				task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 2)},
					Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}
			})
			implement := lifecycleRulesOrder(t, x, task, core.StageImplement, 1)
			claimed, err := ClaimWorkOrder(ctx, st, implement.ID, lifecycleRulesClaim(author.ID))
			requireOK(t, err)
			_, err = submitImplementation(x, core.WorkOrderCmdSubmitForReview, claimed, lifecycleRulesHead)
			requireOK(t, err)
			lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
			lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskDispatchStart})
			jobs, seats := riskReviewRound(task.ID, 2)
			for i := range seats {
				seats[i].HeadSHA = lifecycleRulesHead
			}
			requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, seats))

			before := lifecycleRulesSnap(t, x, task.ID)
			ratings, err := st.ListTaskRiskRatings(ctx, task.ID)
			requireOK(t, err)
			required, hold := store.RiskMergeHold(before.Task, ratings)
			authors, unknown := store.TaskAuthors(before.Events, before.Orders)
			if before.Task.State != core.TaskRunning || before.Task.MergeApproval || len(ratings) != 0 || required != 0 || hold || !slices.Equal(authors, []string{author.ID}) || unknown {
				t.Fatalf("fixture: state=%s merge gate=%t ratings=%+v hold=(%d,%t) authors=%v unknown=%t, want only the author to decide", before.Task.State, before.Task.MergeApproval, ratings, required, hold, authors, unknown)
			}
			for i, seat := range seats {
				if held := lifecycleRulesRead(t, x, task.ID); held.State != core.TaskRunning {
					t.Fatalf("the round settled as %s before seat %d", held.State, i+1)
				}
				requireOK(t, taskops.New(st).AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: task.ID, JobID: seat.JobID, ReviewWorkOrderID: seat.ID, ReviewRound: 1, ReviewSeat: i + 1,
					Verdict: "approve", ReasonCode: "verified", Summary: "The change is correct.", HeadSHA: lifecycleRulesHead, ReviewedCommitSHA: lifecycleRulesHead,
					PolicyVersion: before.Task.PolicyVersion, MergeApproval: before.Task.MergeApproval, MaxBounces: 3}))
			}

			after := lifecycleRulesSnap(t, x, task.ID)
			if after.Task.State != row.state || after.Task.GateKind != row.gate {
				t.Fatalf("%s: got %s/%q, want %s/%q", row.fault, after.Task.State, after.Task.GateKind, row.state, row.gate)
			}
			bound := ""
			if row.state == core.TaskApproved {
				bound = lifecycleRulesHead
			}
			if after.Task.ReviewedHeadSHA != lifecycleRulesHead || after.Task.ApprovedHeadSHA != bound {
				t.Errorf("reviewed head=%q approved head=%q, want %q and %q", after.Task.ReviewedHeadSHA, after.Task.ApprovedHeadSHA, lifecycleRulesHead, bound)
			}
			settled := after.Events[len(before.Events):]
			if got := len(lifecycleRulesEvents(settled, "review.accepted")); got != 2 {
				t.Errorf("accepted verdicts: got %d, want 2", got)
			}
			rounds, moves := lifecycleRulesEvents(settled, "review.round_completed"), lifecycleRulesEvents(settled, "task.state_changed")
			if len(rounds) != 1 || lifecycleRulesPayload(t, rounds[0])["verdict"] != "approve" {
				t.Errorf("settled rounds: got %+v, want one approved round", rounds)
			}
			if len(moves) != 1 {
				t.Fatalf("state changes: got %+v, want one", moves)
			}
			if move := lifecycleRulesPayload(t, moves[0]); move["from"] != string(core.TaskRunning) || move["to"] != string(row.state) || move["command"] != string(row.command) {
				t.Errorf("state change: got %v, want running to %s by %s", move, row.state, row.command)
			}
		})
	}
}

// lifecycleRulesPolicyState is one of the four task states whose refusals a
// review-only policy change skips. cause is the refusal every other policy
// change meets there.
type lifecycleRulesPolicyState struct {
	name  string
	fault string
	cause string
	build func(*testing.T, Fixture) string
	holds func(lifecycleRulesSnapshot) bool
}

// lifecycleRulesPolicyField is one of the six review fields, changed alone.
type lifecycleRulesPolicyField struct {
	name   string
	change store.TaskPolicyChange
	apply  func(*config.PolicyContract)
}

// lifecycleRulesPolicyAct is one policy change with the task before and after.
type lifecycleRulesPolicyAct struct {
	state, input  string
	before, after lifecycleRulesSnapshot
	result        store.SetupChangeResult
	err           error
}

func (a lifecycleRulesPolicyAct) got() string {
	if a.err != nil {
		return a.err.Error()
	}
	return "accepted as " + a.result.ReviewTransition
}

// setupEvents returns the setup events that the act appended.
func (a lifecycleRulesPolicyAct) setupEvents() []core.Event {
	return lifecycleRulesEvents(a.after.Events, "task.setup.changed")[len(lifecycleRulesEvents(a.before.Events, "task.setup.changed")):]
}

// requireAccepted checks one written policy change that moved nothing else.
func (a lifecycleRulesPolicyAct) requireAccepted(t *testing.T, fault string) {
	t.Helper()
	if a.err != nil || a.result.ReviewTransition != "policy_only" {
		t.Errorf("%s: %s %s: got %s, want policy_only", fault, a.state, a.input, a.got())
		return
	}
	moved := a.after.Task
	moved.SetupContract = a.before.Task.SetupContract
	if !reflect.DeepEqual(moved, a.before.Task) || !reflect.DeepEqual(a.after.Orders, a.before.Orders) || !reflect.DeepEqual(a.after.Seats, a.before.Seats) {
		t.Errorf("%s %s moved the task: got %+v, want %+v", a.state, a.input, a.after, a.before)
	}
	if events := a.setupEvents(); len(events) != 1 {
		t.Errorf("%s %s: got %d setup events, want 1", a.state, a.input, len(events))
	}
}

// requireRefused checks one refusal, its cause, and that it wrote nothing.
func (a lifecycleRulesPolicyAct) requireRefused(t *testing.T, fault, cause string, conflict bool) {
	t.Helper()
	if a.err == nil || !strings.Contains(a.err.Error(), cause) || errors.Is(a.err, store.ErrSetupChangeConflict) != conflict {
		t.Errorf("%s: %s %s: got %s, want the refusal %q", fault, a.state, a.input, a.got(), cause)
	}
	a.requireUnwritten(t)
}

func (a lifecycleRulesPolicyAct) requireUnwritten(t *testing.T) {
	t.Helper()
	if !reflect.DeepEqual(a.after, a.before) {
		t.Errorf("%s %s wrote: got %+v, want %+v", a.state, a.input, a.after, a.before)
	}
}

// lifecycleRulesPolicyRun acts on one task. Each act starts from the snapshot
// that the previous one ended with.
type lifecycleRulesPolicyRun struct {
	x       Fixture
	state   string
	id      string
	current lifecycleRulesSnapshot
}

func (r *lifecycleRulesPolicyRun) act(t *testing.T, input, requestID string, change store.TaskPolicyChange) lifecycleRulesPolicyAct {
	t.Helper()
	act := lifecycleRulesPolicyAct{state: r.state, input: input, before: r.current}
	act.result, act.err = ChangeTaskPolicyUnderSideEffectLock(r.x.Context, r.x.Backend, store.SetupChangeRequest{
		TaskID: r.id, RequestID: r.id + "-" + requestID, Reason: "lifecycle rules " + input, Policy: &change})
	r.current = lifecycleRulesSnap(t, r.x, r.id)
	act.after = r.current
	return act
}

func lifecycleRulesPtr[T any](value T) *T { return &value }

// lifecycleRulesContract is a frozen policy that differs from every workspace
// default.
func lifecycleRulesContract() config.PolicyContract {
	return config.PolicyContract{MaxBounces: 4, RefreshReview: config.RefreshReviewFull, LaterRoundReview: config.LaterRoundReviewFull, AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 40,
		Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 2)}, StageTimeouts: config.PolicyStageTimeouts{Implement: "1h", Verify: "1h", Review: "1h"}}
}

func lifecycleRulesPolicyStates() []lifecycleRulesPolicyState {
	policyTask := func(t *testing.T, x Fixture, state core.TaskState, next core.Stage) core.Task {
		t.Helper()
		return lifecycleRulesTask(t, x, func(task *core.Task) {
			task.State, task.NextStage, task.PolicyVersion, task.SetupContract = state, next, 1, lifecycleRulesContract()
		})
	}
	const handoff = "policy changes require a queued or submitted handoff"
	return []lifecycleRulesPolicyState{
		{"approved", "approved rejected field", handoff, func(t *testing.T, x Fixture) string {
			return policyTask(t, x, core.TaskApproved, "").ID
		}, func(s lifecycleRulesSnapshot) bool { return s.Task.State == core.TaskApproved }},
		{"waiting", "waiting rejected field", handoff, func(t *testing.T, x Fixture) string {
			task := policyTask(t, x, core.TaskRunning, core.StageReview)
			lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
			return task.ID
		}, func(s lifecycleRulesSnapshot) bool {
			return s.Task.State == core.TaskAwaiting && s.Task.NextStage == ""
		}},
		{"claim", "claim blocked field", "has a claimed attempt", func(t *testing.T, x Fixture) string {
			task := policyTask(t, x, core.TaskRunning, core.StageImplement)
			order := lifecycleRulesOrder(t, x, task, core.StageImplement, 1)
			_, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, lifecycleRulesClaim("usr-policy"))
			requireOK(t, err)
			return task.ID
		}, func(s lifecycleRulesSnapshot) bool {
			return s.Task.State == core.TaskRunning && len(s.Orders) == 1 && s.Orders[0].Stage == core.StageImplement && s.Orders[0].State == core.WorkOrderClaimed
		}},
		{"verdict", "verdict blocked field", "has an in-flight review verdict", func(t *testing.T, x Fixture) string {
			task := policyTask(t, x, core.TaskRunning, core.StageReview)
			jobs, seats := reviewRound(task.ID, 1)
			requireOK(t, CreateReviewRound(x.Context, x.Backend, task.ID, jobs, seats))
			verdict, err := ClaimWorkOrder(x.Context, x.Backend, seats[0].ID, lifecycleRulesClaim("usr-verdict"))
			requireOK(t, err)
			verdict.State = core.WorkOrderSubmitted
			requireOK(t, UpdateWorkOrder(x.Context, x.Backend, verdict, core.WorkOrderCmdSubmitForReview))
			return task.ID
		}, func(s lifecycleRulesSnapshot) bool {
			states := map[core.WorkOrderState]int{}
			for _, order := range s.Orders {
				if order.Stage == core.StageReview {
					states[order.State]++
				}
			}
			return s.Task.State == core.TaskRunning && len(s.Orders) == 2 && len(s.Seats) == 1 && states[core.WorkOrderSubmitted] == 1 && states[core.WorkOrderQueued] == 1
		}},
	}
}

func lifecycleRulesPolicyFields() []lifecycleRulesPolicyField {
	return []lifecycleRulesPolicyField{
		{"later_round_review", store.TaskPolicyChange{LaterRoundReview: lifecycleRulesPtr(config.LaterRoundReviewDelta)}, func(c *config.PolicyContract) { c.LaterRoundReview = config.LaterRoundReviewDelta }},
		{"max_bounces", store.TaskPolicyChange{MaxBounces: lifecycleRulesPtr(6)}, func(c *config.PolicyContract) { c.MaxBounces = 6 }},
		{"refresh_review", store.TaskPolicyChange{RefreshReview: lifecycleRulesPtr(config.RefreshReviewDelta)}, func(c *config.PolicyContract) { c.RefreshReview = config.RefreshReviewDelta }},
		{"review_min_seats", store.TaskPolicyChange{ReviewMinSeats: lifecycleRulesPtr(3)}, func(c *config.PolicyContract) { c.Review.Seats = make([]config.ReviewSeat, 3) }},
		{"advisory_polish_skip_review", store.TaskPolicyChange{AdvisoryPolishSkipReview: lifecycleRulesPtr(false)}, func(c *config.PolicyContract) { c.AdvisoryPolishSkipReview = false }},
		{"advisory_polish_max_lines", store.TaskPolicyChange{AdvisoryPolishMaxLines: lifecycleRulesPtr(80)}, func(c *config.PolicyContract) { c.AdvisoryPolishMaxLines = 80 }},
	}
}

// runLifecycleRulesPolicy acts first and asserts after, so each subtest reads
// the same acts whichever subtests run. Four tasks carry the whole cross
// product of states and fields, and three more carry the checks that a
// review-only change keeps.
func runLifecycleRulesPolicy(t *testing.T, x Fixture) {
	states, fields := lifecycleRulesPolicyStates(), lifecycleRulesPolicyFields()
	alone, distinct, mixed, verify := map[string][]lifecycleRulesPolicyAct{}, map[string]lifecycleRulesPolicyAct{}, map[string]lifecycleRulesPolicyAct{}, map[string]lifecycleRulesPolicyAct{}
	for _, state := range states {
		id := state.build(t, x)
		run := &lifecycleRulesPolicyRun{x: x, state: state.name, id: id, current: lifecycleRulesSnap(t, x, id)}
		act := func(input string, change store.TaskPolicyChange) lifecycleRulesPolicyAct {
			t.Helper()
			if !state.holds(run.current) {
				t.Fatalf("the %s task no longer holds its state before %s: %+v", state.name, input, run.current)
			}
			return run.act(t, input, input, change)
		}
		for _, field := range fields {
			alone[state.name] = append(alone[state.name], act(field.name, field.change))
		}
		verify[state.name] = act("verify_stage", store.TaskPolicyChange{VerifyStage: lifecycleRulesPtr(true)})
		distinct[state.name] = act("review_distinct_models", store.TaskPolicyChange{ReviewDistinctModels: lifecycleRulesPtr(true)})
		mixed[state.name] = act("later_round_review+review_distinct_models", store.TaskPolicyChange{LaterRoundReview: lifecycleRulesPtr(config.LaterRoundReviewFull), ReviewDistinctModels: lifecycleRulesPtr(true)})
	}
	for _, state := range states {
		t.Run(strings.ToUpper(state.name[:1])+state.name[1:], func(t *testing.T) {
			for _, act := range alone[state.name] {
				act.requireAccepted(t, state.fault)
			}
			verify[state.name].requireRefused(t, state.name+" accepted verify_stage", state.cause, true)
		})
	}
	t.Run("Fields", func(t *testing.T) {
		for _, state := range states {
			for i, field := range fields {
				act := alone[state.name][i]
				want := act.before.Task.SetupContract
				field.apply(&want)
				if reflect.DeepEqual(want, act.before.Task.SetupContract) {
					t.Fatalf("%s %s changes nothing: %+v", state.name, field.name, want)
				}
				if got := act.after.Task.SetupContract; !reflect.DeepEqual(got, want) {
					t.Errorf("field not persisted: %s %s: got %+v, want %+v", state.name, field.name, got, want)
				}
			}
		}
	})
	t.Run("Distinct", func(t *testing.T) {
		for _, state := range states {
			alone[state.name][0].requireAccepted(t, state.fault)
			distinct[state.name].requireRefused(t, "distinct alone skipped refusal", state.cause, true)
		}
	})
	t.Run("Mixed", func(t *testing.T) {
		for _, state := range states {
			alone[state.name][0].requireAccepted(t, state.fault)
			mixed[state.name].requireRefused(t, "mixed request skipped refusal", state.cause, true)
		}
	})
	runLifecycleRulesPolicyKept(t, x, fields)
}

// runLifecycleRulesPolicyKept covers the checks that still refuse a
// review-only change, and the replay that comes before the terminal refusal.
func runLifecycleRulesPolicyKept(t *testing.T, x Fixture, fields []lifecycleRulesPolicyField) {
	start := func(state string, contract config.PolicyContract) *lifecycleRulesPolicyRun {
		t.Helper()
		task := lifecycleRulesTask(t, x, func(task *core.Task) { task.PolicyVersion, task.SetupContract = 1, contract })
		return &lifecycleRulesPolicyRun{x: x, state: state, id: task.ID, current: lifecycleRulesSnap(t, x, task.ID)}
	}
	invalid := []struct {
		field, cause string
		change       store.TaskPolicyChange
	}{
		{"later_round_review", "later_round_review must be full or delta", store.TaskPolicyChange{LaterRoundReview: lifecycleRulesPtr("none")}},
		{"max_bounces", "max_bounces must be at least 1", store.TaskPolicyChange{MaxBounces: lifecycleRulesPtr(0)}},
		{"refresh_review", "refresh_review must be delta or full", store.TaskPolicyChange{RefreshReview: lifecycleRulesPtr("none")}},
		{"review_min_seats", "review_min_seats must be an integer from 1 to 100", store.TaskPolicyChange{ReviewMinSeats: lifecycleRulesPtr(0)}},
		{"advisory_polish_max_lines", "advisory_polish_max_lines must be at least 1", store.TaskPolicyChange{AdvisoryPolishMaxLines: lifecycleRulesPtr(0)}},
	}
	valid := store.TaskPolicyChange{LaterRoundReview: lifecycleRulesPtr(config.LaterRoundReviewDelta), MaxBounces: lifecycleRulesPtr(6), RefreshReview: lifecycleRulesPtr(config.RefreshReviewDelta),
		ReviewMinSeats: lifecycleRulesPtr(3), AdvisoryPolishMaxLines: lifecycleRulesPtr(80)}
	different := valid
	different.MaxBounces = lifecycleRulesPtr(7)

	// One eligible task takes the invalid values, the accepted change, its
	// reuse and replay, and then closes.
	eligible := start("eligible", lifecycleRulesContract())
	refused := map[string]lifecycleRulesPolicyAct{}
	for _, row := range invalid {
		refused[row.field] = eligible.act(t, "invalid "+row.field, "invalid-"+row.field, row.change)
	}
	accepted := eligible.act(t, "valid", "valid", valid)
	reusedOpen := eligible.act(t, "valid", "valid", different)
	_, err := taskops.New(x.Backend).Cancel(x.Context, core.Intervention{TaskID: eligible.id, Action: core.InterventionCancel, ReasonCode: "obsolete"})
	requireOK(t, err)
	eligible.state, eligible.current = "closed", lifecycleRulesSnap(t, x, eligible.id)
	reusedClosed := eligible.act(t, "valid", "valid", different)
	replayed := eligible.act(t, "valid", "valid", valid)
	newClosed := eligible.act(t, "valid", "after-close", valid)

	merged := start("merged", lifecycleRulesContract())
	lifecycleRulesPerform(t, x, merged.id, taskops.Command{Kind: core.TaskMergeRecover})
	merged.current = lifecycleRulesSnap(t, x, merged.id)
	newMerged := merged.act(t, "valid", "after-merge", valid)

	unfrozen := start("unfrozen", config.PolicyContract{})
	overrides := []lifecycleRulesPolicyAct{}
	for _, field := range fields {
		if field.name == "max_bounces" || field.name == "refresh_review" || field.name == "review_min_seats" {
			overrides = append(overrides, unfrozen.act(t, field.name, field.name, field.change))
		}
	}

	requireValid := func(t *testing.T) {
		t.Helper()
		accepted.requireAccepted(t, "valid change refused")
		want := accepted.before.Task.SetupContract
		for _, field := range fields {
			if field.name != "advisory_polish_skip_review" {
				field.apply(&want)
			}
		}
		if got := accepted.after.Task.SetupContract; !reflect.DeepEqual(got, want) {
			t.Errorf("valid change: got %+v, want %+v", got, want)
		}
	}
	t.Run("Invalid", func(t *testing.T) {
		for _, row := range invalid {
			t.Run(row.field, func(t *testing.T) {
				requireValid(t)
				refused[row.field].requireRefused(t, "invalid "+row.field+" accepted", row.cause, false)
			})
		}
	})
	t.Run("Unfrozen", func(t *testing.T) {
		requireValid(t)
		if len(overrides) != 3 {
			t.Fatalf("got %d overrides, want 3", len(overrides))
		}
		for _, act := range overrides {
			act.requireRefused(t, "unfrozen override accepted", "cannot override max_bounces, refresh_review, or review_min_seats on a task without a frozen policy", true)
		}
	})
	t.Run("Terminal", func(t *testing.T) {
		requireValid(t)
		for state, act := range map[core.TaskState]lifecycleRulesPolicyAct{core.TaskClosed: newClosed, core.TaskMerged: newMerged} {
			if act.before.Task.State != state {
				t.Fatalf("the %s task is %s", state, act.before.Task.State)
			}
			act.requireRefused(t, "new terminal change accepted", "cannot change policy", true)
		}
	})
	t.Run("Reuse", func(t *testing.T) {
		requireValid(t)
		for _, act := range []lifecycleRulesPolicyAct{reusedOpen, reusedClosed} {
			act.requireRefused(t, "different request replayed", "was already used for different inputs", true)
		}
	})
	t.Run("Replay", func(t *testing.T) {
		requireValid(t)
		if replayed.before.Task.State != core.TaskClosed {
			t.Fatalf("the replayed task is %s, want closed", replayed.before.Task.State)
		}
		if replayed.err != nil {
			t.Fatalf("closed replay refused: got %s, want the first result", replayed.got())
		}
		requireSameSetupChangeResult(t, "closed task", accepted.result, replayed.result)
		replayed.requireUnwritten(t)
		newClosed.requireRefused(t, "new terminal change accepted", "cannot change policy", true)
	})
}
