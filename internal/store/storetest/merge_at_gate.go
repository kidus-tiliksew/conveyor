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
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runCheckStatusDeadline is the shared check-status storage contract
// (req-review-gates-evidence AC-1.5; component-submission-merge, Check status):
// the deadline and its event commit together, a later read of the same head
// neither moves it nor appends, clearing keeps the head, and a new head starts
// fresh. Every task read returns the columns.
func runCheckStatusDeadline(t *testing.T, x Fixture) {
	st, ctx, workspace := x.Backend, x.Context, x.Workspace
	event := func(id, head, reason string) core.Event {
		return core.Event{TaskID: id, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{"head_sha": head, "reason": reason})}
	}
	count := func(t *testing.T, id string) int {
		t.Helper()
		events, err := st.ListCheckStatusEvents(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		return len(events[id])
	}
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	id := createRunningTask(t, st, ctx, workspace)

	fresh, err := st.GetTask(ctx, id)
	if err != nil || fresh.CheckStatusDeadline != nil || fresh.CheckStatusDeadlineHead != "" {
		t.Fatalf("new task deadline=%v head=%q err=%v", fresh.CheckStatusDeadline, fresh.CheckStatusDeadlineHead, err)
	}
	recorded, err := st.RecordCheckStatusDeadline(ctx, id, "head-a", base, event(id, "head-a", "pending"))
	if err != nil || !recorded {
		t.Fatalf("first record=%t err=%v", recorded, err)
	}
	read := func(t *testing.T, wantHead string, want *time.Time) {
		t.Helper()
		got, err := st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.CheckStatusDeadlineHead != wantHead {
			t.Fatalf("head = %q, want %q", got.CheckStatusDeadlineHead, wantHead)
		}
		if (want == nil) != (got.CheckStatusDeadline == nil) || (want != nil && !got.CheckStatusDeadline.Equal(*want)) {
			t.Fatalf("deadline = %v, want %v", got.CheckStatusDeadline, want)
		}
		listed, err := st.ListTasksFiltered(ctx, store.TaskFilter{States: []core.TaskState{got.State}})
		if err != nil {
			t.Fatal(err)
		}
		for _, candidate := range listed {
			if candidate.ID == id && candidate.CheckStatusDeadlineHead != wantHead {
				t.Fatalf("listed head = %q, want %q", candidate.CheckStatusDeadlineHead, wantHead)
			}
		}
	}
	read(t, "head-a", &base)
	if count(t, id) != 1 {
		t.Fatalf("events = %d, want 1", count(t, id))
	}

	later := base.Add(time.Hour)
	recorded, err = st.RecordCheckStatusDeadline(ctx, id, "head-a", later, event(id, "head-a", "pending"))
	if err != nil || recorded {
		t.Fatalf("second record=%t err=%v, want no change", recorded, err)
	}
	read(t, "head-a", &base)
	if count(t, id) != 1 {
		t.Fatalf("a later read appended: %d", count(t, id))
	}

	cleared, err := st.ClearCheckStatusDeadline(ctx, id)
	if err != nil || !cleared {
		t.Fatalf("clear=%t err=%v", cleared, err)
	}
	read(t, "head-a", nil)
	if cleared, err = st.ClearCheckStatusDeadline(ctx, id); err != nil || cleared {
		t.Fatalf("second clear=%t err=%v", cleared, err)
	}

	recorded, err = st.RecordCheckStatusDeadline(ctx, id, "head-a", later, event(id, "head-a", "pending"))
	if err != nil || !recorded {
		t.Fatalf("pending again record=%t err=%v", recorded, err)
	}
	read(t, "head-a", &later)

	newHead := later.Add(time.Hour)
	recorded, err = st.RecordCheckStatusDeadline(ctx, id, "head-b", newHead, event(id, "head-b", "read_failed"))
	if err != nil || !recorded {
		t.Fatalf("new head record=%t err=%v", recorded, err)
	}
	read(t, "head-b", &newHead)
	if count(t, id) != 3 {
		t.Fatalf("events = %d, want 3", count(t, id))
	}

	if _, err = st.RecordCheckStatusDeadline(ctx, id, " ", later, event(id, "", "")); !errors.Is(err, store.ErrCheckStatusHeadRequired) {
		t.Fatalf("blank head err = %v", err)
	}
	if _, err = st.RecordCheckStatusDeadline(ctx, "missing-task", "head", later, event("missing-task", "head", "")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing task record err = %v", err)
	}
	if _, err = st.ClearCheckStatusDeadline(ctx, "missing-task"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing task clear err = %v", err)
	}

	// The retry enqueues one dispatch_task job, only for an approved gate-off
	// task, and a job that is still active holds the stream.
	if inserted, err := st.EnqueueCheckStatusRetry(ctx, id); err != nil || inserted {
		t.Fatalf("running task enqueue inserted=%t err=%v", inserted, err)
	}
	if _, err = st.EnqueueCheckStatusRetry(ctx, "missing-task"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing task enqueue err = %v", err)
	}
	approved := createTask(t, st, ctx, workspace, core.TaskApproved, "")
	stream := logqueue.StreamFor(queue.DispatchTaskArgs{}.Kind(), approved)
	if inserted, err := st.EnqueueCheckStatusRetry(ctx, approved); err != nil || !inserted {
		t.Fatalf("approved task enqueue inserted=%t err=%v", inserted, err)
	}
	if inserted, err := st.EnqueueCheckStatusRetry(ctx, approved); err != nil || inserted {
		t.Fatalf("second enqueue inserted=%t err=%v", inserted, err)
	}
	job, err := logqueue.Load(ctx, st.Log(), workspace, stream)
	if err != nil || job.Generation != 1 || job.State != logqueue.StateAvailable || job.MaxAttempts != queue.DispatchTaskMaxAttempts {
		t.Fatalf("job=%+v err=%v", job, err)
	}

	// The batch read returns only the check-status kinds in (at, id) order and
	// stays inside the workspace.
	for _, kind := range []string{store.EventCheckHold, store.EventCheckHoldCleared, "merge.requested", store.EventCheckOverride} {
		if err = st.AppendEvent(ctx, core.Event{TaskID: id, Kind: kind, Payload: core.JSONPayload(map[string]any{"head_sha": "head-b"})}); err != nil {
			t.Fatal(err)
		}
	}
	events, err := st.ListCheckStatusEvents(ctx, []string{id, "missing-task"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, recordedEvent := range events[id] {
		kinds = append(kinds, recordedEvent.Kind)
	}
	want := []string{store.EventCheckPending, store.EventCheckPending, store.EventCheckPending, store.EventCheckHold, store.EventCheckHoldCleared}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	if _, listedMissing := events["missing-task"]; listedMissing {
		t.Fatal("a missing task was listed")
	}
	empty, err := st.ListCheckStatusEvents(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty read = %+v, %v", empty, err)
	}
	foreign, err := st.ListCheckStatusEvents(store.WithWorkspace(ctx, workspace+"-foreign"), []string{id})
	if err != nil || len(foreign) != 0 {
		t.Fatalf("foreign workspace read = %+v, %v", foreign, err)
	}
}

// runGateRefresh is the shared contract of the refresh started at the
// merge_approval gate (req-review-gates-evidence AC-4.2, AC-4.7;
// DEC-185(3); feature-stops-clear-themselves change 3;
// component-submission-merge invariants 21 and 31). refresh.review leaves
// awaiting_human only at merge_approval with its stale mark, which commits
// with the transition and binds no approved head. A repeat for the same head
// pair is a no-op, a later submission advances the refresh head, an approved
// round returns the task to merge_approval at the new reviewed head with the
// refresh cleared and no approval, a changes-requested round takes the shared
// bounce, and a frozen refresh scope none that skips moves the reviewed head
// only. Earlier seat coverage cannot satisfy the refresh round.
func runGateRefresh(t *testing.T, x Fixture) {
	st, ctx, workspace := x.Backend, x.Context, x.Workspace
	plane := taskops.New(st)
	const reviewed = "gate-reviewed"
	refresh := func(baseline, head string) taskops.Command {
		return taskops.Command{Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true,
			GateRefresh: &taskops.GateRefresh{Baseline: baseline, Head: head, Scope: "delta", Reason: "head-changed"}}
	}
	count := func(t *testing.T, id, kind string) int {
		t.Helper()
		n := 0
		for _, event := range listEventsOK(t, st, ctx, id) {
			if event.Kind == kind {
				n++
			}
		}
		return n
	}
	lastCommand := func(t *testing.T, id string) core.TaskCommand {
		t.Helper()
		events := listEventsOK(t, st, ctx, id)
		for i := len(events) - 1; i >= 0; i-- {
			if events[i].Kind != "task.state_changed" {
				continue
			}
			var changed struct {
				Command core.TaskCommand `json:"command"`
			}
			requireOK(t, json.Unmarshal(events[i].Payload, &changed))
			return changed.Command
		}
		t.Fatal("no task.state_changed")
		return ""
	}
	// decide records one seat verdict of a review round.
	decide := func(t *testing.T, id string, order core.WorkOrder, verdict, kind, baseline, head string) {
		t.Helper()
		decision := core.ReviewDecision{TaskID: id, JobID: order.JobID, ReviewWorkOrderID: order.ID, ReviewRound: order.ReviewRound, ReviewSeat: order.ReviewSeat,
			Verdict: verdict, ReasonCode: "verified", Summary: verdict, MaxBounces: 3, ReviewedCommitSHA: head,
			ReviewKind: kind, BaselineSHA: baseline, HeadSHA: head, Level: core.L2, PolicyVersion: 1, MergeApproval: true}
		if verdict == "changes_requested" {
			decision.ReasonCode, decision.Feedback = "fix", "fix the new commits"
			decision.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "regression", RequestedFix: "fix"}}
		}
		requireOK(t, plane.AcceptReviewDecision(ctx, decision))
	}
	// round opens a two-seat review round of kind at the task's refresh pair.
	round := func(t *testing.T, id string, number int, kind, baseline, head string) []core.WorkOrder {
		t.Helper()
		jobs, orders := reviewRound(id, number)
		for i := range orders {
			orders[i].ReviewKind, orders[i].BaselineSHA, orders[i].HeadSHA = kind, baseline, head
		}
		requireOK(t, CreateReviewRound(ctx, st, id, jobs, orders))
		return orders
	}
	// gateTask files a task whose first review round approved reviewed, so
	// the round took gate.merge and recorded seat coverage at that head.
	gateTask := func(t *testing.T) string {
		t.Helper()
		id := core.NewTaskID()
		requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, NextStage: core.StageReview, MergeApproval: true, PolicyVersion: 1, Level: core.L2, CreatedAt: time.Now().UTC()}))
		for _, order := range round(t, id, 1, "", "", reviewed) {
			decide(t, id, order, "approve", "", "", reviewed)
		}
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval || task.ReviewedHeadSHA != reviewed || task.ApprovedHeadSHA != "" {
			t.Fatalf("gate task=%+v", task)
		}
		return id
	}
	assertMarked := func(t *testing.T, id, baseline, head string) {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		if task.State != core.TaskQueued || task.GateKind != "" || task.NextStage != core.StageReview || !task.ApprovalStale ||
			task.RefreshBaselineSHA != baseline || task.RefreshHeadSHA != head || task.RefreshReviewScope != "delta" ||
			task.ReviewedHeadSHA != head || task.ApprovedHeadSHA != "" {
			t.Fatalf("marked task=%+v", task)
		}
	}

	t.Run("guarded transition and replay", func(t *testing.T) {
		id := gateTask(t)
		before := len(listEventsOK(t, st, ctx, id))
		for name, command := range map[string]taskops.Command{
			"without the stale mark":   {Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true},
			"with equal heads":         refresh(reviewed, reviewed),
			"with a none scope":        {Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true, GateRefresh: &taskops.GateRefresh{Baseline: reviewed, Head: "gate-new", Scope: "none"}},
			"on another command":       {Kind: core.TaskRecoverRefresh, NextStage: core.StageReview, ProjectStages: true, GateRefresh: &taskops.GateRefresh{Baseline: reviewed, Head: "gate-new", Scope: "delta"}},
			"no conflict edge":         {Kind: core.TaskConflictDispatch, NextStage: core.StageImplement, ProjectStages: true},
			"from a stale merge state": {Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true, GateRefresh: &taskops.GateRefresh{Baseline: reviewed, Head: "gate-new", Scope: "delta"}},
		} {
			if _, err := plane.Perform(ctx, id, command); err == nil {
				t.Fatalf("%s: refresh.review accepted", name)
			}
		}
		if after := len(listEventsOK(t, st, ctx, id)); after != before {
			t.Fatalf("refused commands appended %d events", after-before)
		}
		// A baseline that is not the reviewed head is a no-op.
		if out, err := plane.Perform(ctx, id, refresh("other-head", "gate-new")); err != nil || !out.NoOp {
			t.Fatalf("other baseline out=%+v err=%v", out, err)
		}
		out, err := plane.Perform(ctx, id, refresh(reviewed, "gate-new"))
		if err != nil || out.NoOp || out.Task.State != core.TaskQueued || out.Task.ApprovedHeadSHA != "" || !out.Task.ApprovalStale {
			t.Fatalf("gate refresh out=%+v err=%v", out, err)
		}
		assertMarked(t, id, reviewed, "gate-new")
		if lastCommand(t, id) != core.TaskRefreshReview || count(t, id, "approval.stale") != 1 || count(t, id, "approval.bound") != 0 {
			t.Fatalf("events=%v", listEventsOK(t, st, ctx, id))
		}
		// The same pair again is a no-op and appends nothing.
		events := len(listEventsOK(t, st, ctx, id))
		if out, err := plane.Perform(ctx, id, refresh(reviewed, "gate-new")); err != nil || !out.NoOp {
			t.Fatalf("replay out=%+v err=%v", out, err)
		}
		if len(listEventsOK(t, st, ctx, id)) != events {
			t.Fatal("replay appended events")
		}
		assertMarked(t, id, reviewed, "gate-new")
		// refresh.review at another gate is the typed transition error.
		other := createRunningTask(t, st, ctx, workspace)
		_, err = plane.Perform(ctx, other, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true})
		requireOK(t, err)
		if out, err := plane.Perform(ctx, other, refresh(reviewed, "gate-new")); err == nil && !out.NoOp {
			t.Fatalf("refresh.review left the plan approval gate: %+v", out.Task)
		}
		var invalid *core.ErrInvalidTransition
		if _, err := plane.Perform(ctx, other, taskops.Command{Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true}); !errors.As(err, &invalid) {
			t.Fatalf("refresh.review at the plan approval gate err=%v, want the typed transition error", err)
		}
		if task, _ := st.GetTask(ctx, other); task.GateKind != core.GateKindPlanApproval || task.ApprovalStale {
			t.Fatalf("plan gate task=%+v", task)
		}
	})

	t.Run("advance, approve, and return to the gate", func(t *testing.T) {
		id := gateTask(t)
		_, err := plane.Perform(ctx, id, refresh(reviewed, "gate-new"))
		requireOK(t, err)
		_, err = plane.Perform(ctx, id, taskops.Command{Kind: core.TaskDispatchStart})
		requireOK(t, err)
		// A later submission advances the refresh head and keeps the
		// baseline and the empty approval (invariant 31).
		requireOK(t, st.AdvanceTaskRefreshHead(ctx, id, "gate-fix"))
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		if task.RefreshBaselineSHA != reviewed || task.RefreshHeadSHA != "gate-fix" || task.ReviewedHeadSHA != "gate-fix" || task.ApprovedHeadSHA != "" || !task.ApprovalStale {
			t.Fatalf("advanced task=%+v", task)
		}
		// Seat coverage from the first round cannot satisfy the refresh
		// round: one approving seat of two leaves it pending.
		orders := round(t, id, 2, "refresh", reviewed, "gate-fix")
		decide(t, id, orders[0], "approve", "refresh", reviewed, "gate-fix")
		if task, _ = st.GetTask(ctx, id); task.State != core.TaskRunning || count(t, id, "review.round_pending") == 0 {
			t.Fatalf("one seat settled the refresh round: %+v", task)
		}
		decide(t, id, orders[1], "approve", "refresh", reviewed, "gate-fix")
		task, err = st.GetTask(ctx, id)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval || task.ReviewedHeadSHA != "gate-fix" ||
			task.ApprovedHeadSHA != "" || task.ApprovalStale || task.RefreshBaselineSHA != "" || task.RefreshHeadSHA != "" || task.RefreshReviewScope != "" {
			t.Fatalf("returned task=%+v", task)
		}
		if lastCommand(t, id) != core.TaskGateMerge || count(t, id, "approval.bound") != 0 || count(t, id, "intervention.approve") != 0 {
			t.Fatalf("events=%v", listEventsOK(t, st, ctx, id))
		}
		if approvals, err := st.ListTaskApprovals(ctx, id); err != nil || len(approvals) != 0 {
			t.Fatalf("approvals=%+v err=%v", approvals, err)
		}
		listed, err := st.ListTasksFiltered(ctx, store.TaskFilter{States: []core.TaskState{core.TaskAwaiting}})
		requireOK(t, err)
		for _, candidate := range listed {
			if candidate.ID == id && (candidate.ApprovedHeadSHA != "" || candidate.ApprovalStale || candidate.ReviewedHeadSHA != "gate-fix") {
				t.Fatalf("listed task=%+v", candidate)
			}
		}
		// A fresh gate episode starts from the new reviewed head.
		_, err = plane.Perform(ctx, id, refresh("gate-fix", "gate-next"))
		requireOK(t, err)
		assertMarked(t, id, "gate-fix", "gate-next")
	})

	t.Run("changes requested takes the shared bounce", func(t *testing.T) {
		id := gateTask(t)
		_, err := plane.Perform(ctx, id, refresh(reviewed, "gate-new"))
		requireOK(t, err)
		_, err = plane.Perform(ctx, id, taskops.Command{Kind: core.TaskDispatchStart})
		requireOK(t, err)
		bounced := count(t, id, "pipeline.bounced")
		for _, order := range round(t, id, 2, "refresh", reviewed, "gate-new") {
			decide(t, id, order, "changes_requested", "refresh", reviewed, "gate-new")
		}
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		if count(t, id, "pipeline.bounced") != bounced+1 || task.State != core.TaskQueued || task.NextStage != core.StageImplement || task.ApprovedHeadSHA != "" || !task.ApprovalStale {
			t.Fatalf("bounced task=%+v bounces=%d", task, count(t, id, "pipeline.bounced")-bounced)
		}
	})

	t.Run("skip under a frozen none moves the reviewed head only", func(t *testing.T) {
		id := gateTask(t)
		requireOK(t, st.SkipTaskRefresh(ctx, id, "gate-skip", "clean-update"))
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval || task.ReviewedHeadSHA != "gate-skip" ||
			task.ApprovedHeadSHA != "" || task.ApprovalStale || task.RefreshHeadSHA != "" {
			t.Fatalf("skipped task=%+v", task)
		}
		events := listEventsOK(t, st, ctx, id)
		var skipped map[string]any
		for _, event := range events {
			if event.Kind == "review.refresh_skipped" {
				requireOK(t, json.Unmarshal(event.Payload, &skipped))
			}
		}
		if skipped["approved_head"] != reviewed || skipped["new_head"] != "gate-skip" || skipped["reason_code"] != "clean-update" {
			t.Fatalf("review.refresh_skipped=%v", skipped)
		}
		requireOK(t, st.SkipTaskRefresh(ctx, id, "gate-skip", "clean-update"))
		if len(listEventsOK(t, st, ctx, id)) != len(events) {
			t.Fatal("a repeated skip appended events")
		}
		if orders, err := st.ListTaskWorkOrders(ctx, id); err != nil || len(orders) != 2 {
			t.Fatalf("orders=%d err=%v, want only the first round", len(orders), err)
		}
	})
}

// gateProofState is what one task has recorded. Text is its JSON, taken at the
// read, so a later change through a value that the read shares with the store
// still shows.
type gateProofState struct {
	Task          core.Task
	Interventions []core.Intervention
	Events        []core.Event
	Approvals     []core.TaskApproval
	Text          string
}

func gateProofRead(t *testing.T, x Fixture, id string) gateProofState {
	t.Helper()
	var state gateProofState
	var err error
	state.Task, err = x.Backend.GetTask(x.Context, id)
	requireOK(t, err)
	state.Interventions, err = x.Backend.ListInterventions(x.Context, id)
	requireOK(t, err)
	state.Events, err = x.Backend.ListEvents(x.Context, id)
	requireOK(t, err)
	state.Approvals, err = x.Backend.ListTaskApprovals(x.Context, id)
	requireOK(t, err)
	raw, err := json.Marshal([]any{state.Task, state.Interventions, state.Events, state.Approvals})
	requireOK(t, err)
	state.Text = string(raw)
	return state
}

// payloads returns the decoded payloads of the events of kind, in order.
func (s gateProofState) payloads(t *testing.T, kind string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, event := range s.Events {
		if event.Kind == kind {
			payload := map[string]any{}
			requireOK(t, json.Unmarshal(event.Payload, &payload))
			out = append(out, payload)
		}
	}
	return out
}

// runGateProofAtomic is the shared contract of the confirmed merge at the
// merge_approval gate (DEC-271): the operator's intervention, the bound head
// with its event, the confirmation event, and the merged state commit
// together. When the confirmation event cannot be written, none of them
// commit and the task stays at the gate.
func runGateProofAtomic(t *testing.T, x Fixture) {
	const head = "gate-proof-head"
	actor := core.Actor{ID: store.UserActorID("usr-gate-proof"), Role: core.ActorUser}
	x.Context = store.WithActor(x.Context, actor)
	plane := taskops.New(x.Backend)
	gate := func(t *testing.T, edit func(*core.Task)) gateProofState {
		t.Helper()
		task := lifecycleRulesTask(t, x, func(task *core.Task) {
			task.ReviewedHeadSHA, task.MergeApproval, task.PolicyVersion = head, true, 1
			if edit != nil {
				edit(task)
			}
		})
		lifecycleRulesPerform(t, x, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
		state := gateProofRead(t, x, task.ID)
		if state.Task.State != core.TaskAwaiting || state.Task.GateKind != core.GateKindMergeApproval || state.Task.ReviewedHeadSHA != head || state.Task.ApprovedHeadSHA != "" ||
			len(state.Interventions) != 0 || len(state.Approvals) != 0 {
			t.Fatalf("gate state=%s, want a fresh merge gate at %s", state.Text, head)
		}
		return state
	}
	merge := func(id, confirmationActor string, final *core.TaskApproval) (core.Task, error) {
		return plane.MergeAtGateWithApproval(x.Context, core.Intervention{TaskID: id, Action: core.InterventionApprove, ReasonCode: "merge-at-gate"}, head,
			core.Event{TaskID: id, Kind: "merge.confirmed", ActorID: confirmationActor, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"head_sha": head})}, final)
	}

	merged := gate(t, nil)
	out, err := merge(merged.Task.ID, actor.ID, nil)
	requireOK(t, err)
	after := gateProofRead(t, x, merged.Task.ID)
	if len(after.Interventions) != 1 || after.Interventions[0].Action != core.InterventionApprove || after.Interventions[0].ActorID != actor.ID || after.Interventions[0].ReasonCode != "merge-at-gate" {
		t.Fatalf("want merge-at-gate intervention by %s, got %+v", actor.ID, after.Interventions)
	}
	if after.Task.ApprovedHeadSHA != head {
		t.Fatalf("approved head: want H %q, got %q", head, after.Task.ApprovedHeadSHA)
	}
	if bound := after.payloads(t, "approval.bound"); len(bound) != 1 || bound[0]["approved_head"] != head {
		t.Fatalf("want one approval.bound at %s, got %v", head, bound)
	}
	if confirmed := after.payloads(t, "merge.confirmed"); len(confirmed) != 1 || confirmed[0]["head_sha"] != head {
		t.Fatalf("want one merge.confirmed at %s, got %v", head, confirmed)
	}
	if after.Task.State != core.TaskMerged || out.State != core.TaskMerged {
		t.Fatalf("want merged state, got stored %s and returned %s", after.Task.State, out.State)
	}
	var order []string
	for _, event := range after.Events[len(merged.Events):] {
		switch event.Kind {
		case "intervention.approve", "approval.bound", "merge.confirmed", "task.state_changed":
			order = append(order, event.Kind)
		}
	}
	if want := []string{"intervention.approve", "approval.bound", "merge.confirmed", "task.state_changed"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("event order=%v, want %v", order, want)
	}
	if len(after.Approvals) != 0 {
		t.Fatalf("approvals=%+v, want none without a final approval", after.Approvals)
	}

	// Only the confirmation's actor differs. SQL stores refuse it at the event
	// write, after the intervention and the bound head are written.
	before := gate(t, nil)
	if _, err = merge(before.Task.ID, actor.ID+"\x00", nil); err == nil {
		t.Fatal("a confirmation actor with a NUL byte was accepted")
	}
	refused := gateProofRead(t, x, before.Task.ID)
	if refused.Task.State != core.TaskAwaiting || refused.Task.GateKind != core.GateKindMergeApproval {
		t.Fatalf("refusal left state=%s gate=%s, want awaiting merge approval", refused.Task.State, refused.Task.GateKind)
	}
	if len(refused.Interventions) != 0 {
		t.Fatalf("refusal left an intervention: got %+v, want none", refused.Interventions)
	}
	if bound, confirmed := refused.payloads(t, "approval.bound"), refused.payloads(t, "merge.confirmed"); len(bound) != 0 || len(confirmed) != 0 {
		t.Fatalf("refusal left approval.bound=%v merge.confirmed=%v, want none", bound, confirmed)
	}
	if refused.Task.ReviewedHeadSHA != head || refused.Task.ApprovedHeadSHA != "" {
		t.Fatalf("refusal left reviewed head %q and approved head %q, want %q and none", refused.Task.ReviewedHeadSHA, refused.Task.ApprovedHeadSHA, head)
	}
	if !reflect.DeepEqual(refused, before) {
		t.Fatalf("refusal changed the task: got %s, want %s", refused.Text, before.Text)
	}

	// A merge that carries a final approval records one, so the approval reads
	// above do report a recorded approval.
	control := gate(t, func(task *core.Task) {
		task.SetupContract = config.PolicyContract{Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}
	})
	_, err = merge(control.Task.ID, actor.ID, &core.TaskApproval{TaskID: control.Task.ID, Kind: core.TaskApprovalPerson, HeadSHA: head, ReviewRound: 1, UserID: "usr-gate-proof", Source: "merge"})
	requireOK(t, err)
	if recorded := gateProofRead(t, x, control.Task.ID).Approvals; len(recorded) != 1 || recorded[0].UserID != "usr-gate-proof" || recorded[0].HeadSHA != head {
		t.Fatalf("final approvals=%+v, want one by usr-gate-proof at %s", recorded, head)
	}
}
