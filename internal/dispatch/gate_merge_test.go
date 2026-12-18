package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// Tests for the one-act operator merge at the merge_approval gate
// (DEC-64(1)-(7); component-submission-merge).

const gateHead = "reviewed-head"

var gateOperator = core.Actor{ID: store.UserActorID("usr-approver"), Role: core.ActorUser}

type gateForge struct {
	mu     sync.Mutex
	pr     githubtrigger.PullRequest
	merges int
	answer func(*githubtrigger.PullRequest) error
}

func (f *gateForge) view(context.Context, string, string) (githubtrigger.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pr, nil
}

func (f *gateForge) merge(ctx context.Context, _ string, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.merges++
	if head := githubtrigger.ExpectedHead(ctx); head != gateHead {
		return githubtrigger.StatusError(http.StatusConflict, errors.New("merge did not pin the reviewed head: "+head))
	}
	if f.answer != nil {
		return f.answer(&f.pr)
	}
	f.pr.Merged, f.pr.State, f.pr.MergeCommitSHA, f.pr.MergedBy = true, "closed", "landed", "conveyor-app"
	return nil
}

func gateMergeFixture(t *testing.T, id string) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge) {
	t.Helper()
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	st := mergeIdentityStore{store.NewMemory()}
	task := enterMergeGate(t, st, ctx, id, gateHead, "", true)
	openPullRequest(t, st, ctx, task.ID, 7, gateHead)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, HeadRef: task.Branch, URL: "https://github.test/acme/app/pull/7"}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	return ctx, st, task, d, forge
}

func countKind(kinds []string, kind string) int {
	n := 0
	for _, k := range kinds {
		if k == kind {
			n++
		}
	}
	return n
}

func lastPayload(t *testing.T, st store.Store, ctx context.Context, id, kind string) map[string]any {
	t.Helper()
	events, _ := st.ListEvents(ctx, id)
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == kind {
			var payload map[string]any
			if err := json.Unmarshal(events[i].Payload, &payload); err != nil {
				t.Fatal(err)
			}
			return payload
		}
	}
	t.Fatalf("no %s event", kind)
	return nil
}

func lastStateCommand(t *testing.T, st store.Store, ctx context.Context, id string) core.TaskCommand {
	t.Helper()
	var changed struct {
		Command core.TaskCommand `json:"command"`
	}
	payload, _ := json.Marshal(lastPayload(t, st, ctx, id, "task.state_changed"))
	_ = json.Unmarshal(payload, &changed)
	return changed.Command
}

func assertGatePending(t *testing.T, st store.Store, ctx context.Context, id string) {
	t.Helper()
	current, err := st.GetTask(ctx, id)
	if err != nil || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ApprovedHeadSHA != "" {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if items, _ := st.ListInterventions(ctx, id); len(items) != 0 {
		t.Fatalf("interventions=%+v", items)
	}
}

func assertGateMergedBy(t *testing.T, st store.Store, ctx context.Context, id, userID string) {
	t.Helper()
	current, err := st.GetTask(ctx, id)
	if err != nil || current.State != core.TaskMerged || current.ApprovedHeadSHA != gateHead {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	items, _ := st.ListInterventions(ctx, id)
	if len(items) != 1 || items[0].Action != core.InterventionApprove || items[0].ActorID != store.UserActorID(userID) {
		t.Fatalf("interventions=%+v", items)
	}
	if confirmed := lastPayload(t, st, ctx, id, "merge.confirmed"); confirmed["approving_operator_user_id"] != userID || confirmed["head_sha"] != gateHead {
		t.Fatalf("merge.confirmed=%v", confirmed)
	}
	if command := lastStateCommand(t, st, ctx, id); command != core.TaskInterventionMerge {
		t.Fatalf("state command=%s", command)
	}
	kinds := eventKinds(t, st, ctx, id)
	if countKind(kinds, "merge.reconciled") != 0 || countKind(kinds, "merge.confirmed") != 1 {
		t.Fatalf("events=%v", kinds)
	}
}

func TestMergeAtGateOneActMerges(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-one-act")
	before := len(eventKinds(t, st, ctx, task.ID))
	out, err := d.MergeAtGate(ctx, task, gateOperator)
	if err != nil || out.State != core.TaskMerged {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
	kinds := eventKinds(t, st, ctx, task.ID)[before:]
	want := []string{"merge.requested", "intervention.approve", "approval.bound", "merge.confirmed", "task.state_changed"}
	for i, kind := range want {
		if i >= len(kinds) || kinds[i] != kind {
			t.Fatalf("appended=%v want prefix %v", kinds, want)
		}
	}
	if requested := lastPayload(t, st, ctx, task.ID, "merge.requested"); requested["head_sha"] != gateHead || requested["approving_operator_user_id"] != "usr-approver" || requested["gate_kind"] != string(core.GateKindMergeApproval) {
		t.Fatalf("merge.requested=%v", requested)
	}
	if forge.merges != 1 {
		t.Fatalf("merges=%d", forge.merges)
	}
	// A repeated act answers the merged task and appends nothing (R3).
	after := len(eventKinds(t, st, ctx, task.ID))
	if again, err := d.MergeAtGate(ctx, task, gateOperator); err != nil || again.State != core.TaskMerged || len(eventKinds(t, st, ctx, task.ID)) != after || forge.merges != 1 {
		t.Fatalf("repeat out=%+v err=%v merges=%d", again, err, forge.merges)
	}
}

func TestMergeAtGateRefusesUnlessMergeable(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		pr         func(*githubtrigger.PullRequest)
		conflict   bool
	}{
		{name: "conflicting", want: "CONFLICTING", pr: func(pr *githubtrigger.PullRequest) { pr.Mergeable = "CONFLICTING" }},
		{name: "unknown", want: "UNKNOWN", pr: func(pr *githubtrigger.PullRequest) { pr.Mergeable = "UNKNOWN" }},
		{name: "active conflict fix", want: "UNKNOWN", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, task, d, forge := gateMergeFixture(t, "gate-refuse-"+tc.want)
			if tc.pr != nil {
				tc.pr(&forge.pr)
			}
			if tc.conflict {
				job := core.Job{ID: task.ID + "-fix", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
				if err := st.CreateJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict"}); err != nil {
					t.Fatal(err)
				}
			}
			before := len(eventKinds(t, st, ctx, task.ID))
			orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
			_, err := d.MergeAtGate(ctx, task, gateOperator)
			var notReady *ErrGateMergeNotReady
			if !errors.As(err, &notReady) || notReady.State != tc.want {
				t.Fatalf("err=%v want readiness %s", err, tc.want)
			}
			if after := len(eventKinds(t, st, ctx, task.ID)); after != before || forge.merges != 0 {
				t.Fatalf("appended %d events merges=%d", after-before, forge.merges)
			}
			if now, _ := st.ListTaskWorkOrders(ctx, task.ID); len(now) != len(orders) {
				t.Fatalf("orders=%+v", now)
			}
			assertGatePending(t, st, ctx, task.ID)
		})
	}
	// A moved head is no longer a plain refusal: the act starts the review
	// of the new commits, records no approval or merge request, and answers
	// STALE with the started message (req-review-gates-evidence AC-4.7;
	// DEC-185(3)). TestGateRefreshStartsOnceFromEachTrigger covers the rest.
	t.Run("stale", func(t *testing.T) {
		ctx, st, task, d, forge := gateMergeFixture(t, "gate-refuse-STALE")
		forge.pr.HeadSHA, forge.pr.BaseSHA = "moved-head", "base"
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		var notReady *ErrGateMergeNotReady
		if !errors.As(err, &notReady) || notReady.State != "STALE" || notReady.Refresh != GateRefreshStarted {
			t.Fatalf("err=%v want readiness STALE with the refresh started", err)
		}
		current, _ := st.GetTask(ctx, task.ID)
		if current.State != core.TaskQueued || current.GateKind != "" || current.ApprovedHeadSHA != "" || !current.ApprovalStale || forge.merges != 0 {
			t.Fatalf("task=%+v merges=%d", current, forge.merges)
		}
		if items, _ := st.ListInterventions(ctx, task.ID); len(items) != 0 {
			t.Fatalf("interventions=%+v", items)
		}
		if n := countKind(eventKinds(t, st, ctx, task.ID), "merge.requested"); n != 0 {
			t.Fatalf("merge.requested=%d", n)
		}
	})
}

func TestMergeAtGateRefusedOutsideGate(t *testing.T) {
	ctx, st, task, d, _ := gateMergeFixture(t, "gate-outside")
	if err := d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove}); err != nil {
		t.Fatal(err)
	}
	approved, _ := st.GetTask(ctx, task.ID)
	if _, err := d.MergeAtGate(ctx, approved, gateOperator); err == nil {
		t.Fatal("approved task merged through the gate act")
	}
}

func TestMergeAtGateForgeRefusal(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-refusal")
	forge.answer = func(*githubtrigger.PullRequest) error {
		return githubtrigger.StatusError(http.StatusMethodNotAllowed, errors.New("405 not mergeable"))
	}
	if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.Is(err, ErrGateMergeRefused) {
		t.Fatalf("err=%v", err)
	}
	if failed := lastPayload(t, st, ctx, task.ID, "merge.failed"); failed["reason_code"] != "forge_merge_failed" {
		t.Fatalf("merge.failed=%v", failed)
	}
	assertGatePending(t, st, ctx, task.ID)
}

func TestMergeAtGateUnconfirmed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(*githubtrigger.PullRequest) error
	}{
		{name: "not merged", answer: func(*githubtrigger.PullRequest) error { return nil }},
		{name: "5xx", answer: func(*githubtrigger.PullRequest) error {
			return githubtrigger.StatusError(http.StatusBadGateway, errors.New("502"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, task, d, forge := gateMergeFixture(t, "gate-unconfirmed")
			forge.answer = tc.answer
			if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.Is(err, ErrGateMergeUnconfirmed) {
				t.Fatalf("err=%v", err)
			}
			if failed := lastPayload(t, st, ctx, task.ID, "merge.failed"); failed["reason_code"] != "merge_unconfirmed" {
				t.Fatalf("merge.failed=%v", failed)
			}
			assertGatePending(t, st, ctx, task.ID)
			// The forge merges later: the observation credits the requester.
			forge.pr.Merged, forge.pr.State, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "landed", "someone"
			current, _ := st.GetTask(ctx, task.ID)
			if matched, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", current.ID, forge.pr); err != nil || !matched {
				t.Fatalf("matched=%v err=%v", matched, err)
			}
			assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
		})
	}
}

func TestMergeAtGateVerificationFailed(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-verification")
	forge.answer = func(pr *githubtrigger.PullRequest) error {
		pr.Merged, pr.State, pr.HeadSHA, pr.MergeCommitSHA = true, "closed", "other-head", "landed"
		return nil
	}
	if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.Is(err, ErrGateMergeUnconfirmed) {
		t.Fatalf("err=%v", err)
	}
	if failed := lastPayload(t, st, ctx, task.ID, "merge.failed"); failed["reason_code"] != "merge_verification_failed" {
		t.Fatalf("merge.failed=%v", failed)
	}
	assertGatePending(t, st, ctx, task.ID)
}

func TestObservedGateMergeCreditsPendingRequest(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-observed-pending")
	forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
	_, _ = d.MergeAtGate(ctx, task, gateOperator)
	forge.pr.Merged, forge.pr.State, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "landed", "conveyor-app"
	if matched, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", task.ID, forge.pr); err != nil || !matched {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
	assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
}

func assertRecoveredOutside(t *testing.T, st store.Store, ctx context.Context, id string) {
	t.Helper()
	current, _ := st.GetTask(ctx, id)
	if current.State != core.TaskMerged || lastStateCommand(t, st, ctx, id) != core.TaskMergeRecover {
		t.Fatalf("task=%+v command=%s", current, lastStateCommand(t, st, ctx, id))
	}
	if reconciled := reconciledPayload(t, st, ctx, id); reconciled["result"] != "merged_outside_conveyor" || reconciled["merged_by"] != "github-operator" {
		t.Fatalf("merge.reconciled=%v", reconciled)
	}
	if items, _ := st.ListInterventions(ctx, id); len(items) != 0 {
		t.Fatalf("interventions=%+v", items)
	}
}

func observeOutside(t *testing.T, ctx context.Context, d *Dispatcher, forge *gateForge, id string) {
	t.Helper()
	forge.pr.Merged, forge.pr.State, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "landed", "github-operator"
	if matched, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", id, forge.pr); err != nil || !matched {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
}

func TestObservedGateMergeNoRequest(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-observed-none")
	observeOutside(t, ctx, d, forge, task.ID)
	assertRecoveredOutside(t, st, ctx, task.ID)
}

func TestObservedGateMergeAfterForgeRefusalUsesRecover(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-observed-refused")
	forge.answer = func(*githubtrigger.PullRequest) error {
		return githubtrigger.StatusError(http.StatusConflict, errors.New("409 head moved"))
	}
	_, _ = d.MergeAtGate(ctx, task, gateOperator)
	observeOutside(t, ctx, d, forge, task.ID)
	assertRecoveredOutside(t, st, ctx, task.ID)
}

func TestObservedGateMergeOtherHeadRequest(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-observed-other")
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.requested", Payload: core.JSONPayload(map[string]any{"head_sha": "other-head", "gate_kind": core.GateKindMergeApproval, "approving_operator_user_id": "usr-approver"})}); err != nil {
		t.Fatal(err)
	}
	observeOutside(t, ctx, d, forge, task.ID)
	assertRecoveredOutside(t, st, ctx, task.ID)
}

func TestPendingGateMergeRequestIgnoresEarlierEpisode(t *testing.T) {
	request := core.JSONPayload(map[string]any{"head_sha": gateHead, "gate_kind": core.GateKindMergeApproval, "approving_operator_user_id": "usr-approver"})
	gate := core.JSONPayload(map[string]any{"command": core.TaskGateMerge})
	refused := core.JSONPayload(map[string]any{"reason_code": "forge_merge_failed"})
	unconfirmed := core.JSONPayload(map[string]any{"reason_code": "merge_unconfirmed"})
	for _, tc := range []struct {
		name   string
		events []core.Event
		want   bool
	}{
		{name: "no gate", events: []core.Event{{Kind: "merge.requested", Payload: request}}},
		{name: "earlier episode", events: []core.Event{{Kind: "task.state_changed", Payload: gate}, {Kind: "merge.requested", Payload: request}, {Kind: "task.state_changed", Payload: gate}}},
		{name: "other command after gate", events: []core.Event{{Kind: "task.state_changed", Payload: gate}, {Kind: "merge.requested", Payload: request}, {Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": core.TaskMergeRecover})}}, want: true},
		{name: "current episode", events: []core.Event{{Kind: "task.state_changed", Payload: gate}, {Kind: "merge.requested", Payload: request}}, want: true},
		{name: "refused", events: []core.Event{{Kind: "task.state_changed", Payload: gate}, {Kind: "merge.requested", Payload: request}, {Kind: "merge.failed", Payload: refused}}},
		{name: "unconfirmed stays pending", events: []core.Event{{Kind: "task.state_changed", Payload: gate}, {Kind: "merge.requested", Payload: request}, {Kind: "merge.failed", Payload: unconfirmed}}, want: true},
	} {
		if got, pending := pendingGateMergeRequest(tc.events); pending != tc.want || (pending && got.OperatorUserID != "usr-approver") {
			t.Fatalf("%s: pending=%v request=%+v", tc.name, pending, got)
		}
	}
}

// TestGateEpisodeAfterRefreshRoundAcceptedThroughReviewAccept drives a gate-on
// task through a refresh round (review.accept, DEC-64(8)), then a first
// acceptance that enters the merge_approval gate, then an unconfirmed operator
// merge observed at the head. The refresh round leaves no gate.merge in the
// log, so the real gate episode owns its request (component-submission-merge v6).
func TestGateEpisodeAfterRefreshRoundAcceptedThroughReviewAccept(t *testing.T) {
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	st := mergeIdentityStore{store.NewMemory()}
	id := "gate-after-refresh"
	task := core.Task{
		ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id,
		State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "refresh-base", ApprovedHeadSHA: "refresh-base",
		RefreshBaselineSHA: "refresh-base", RefreshHeadSHA: "refresh-head", RefreshReviewScope: "delta",
		MergeApproval: true, PolicyVersion: 1, Level: core.L2, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	acceptRound := func(round int, kind, head string) {
		t.Helper()
		jobID := fmt.Sprintf("%s-review-%d", id, round)
		job := core.Job{ID: jobID, TaskID: id, Stage: core.StageReview, State: core.JobPending}
		order := core.WorkOrder{ID: jobID, JobID: jobID, TaskID: id, Stage: core.StageReview, ReviewRound: round, ReviewSeat: 1,
			QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour)}
		if err := storetest.CreateReviewRound(ctx, st, id, []core.Job{job}, []core.WorkOrder{order}); err != nil {
			t.Fatal(err)
		}
		decision := core.ReviewDecision{TaskID: id, JobID: jobID, ReviewWorkOrderID: jobID, ReviewRound: round, ReviewSeat: 1,
			Verdict: "approve", ReasonCode: "verified", Summary: "accepted", MaxBounces: 3, ReviewedCommitSHA: head,
			ReviewKind: kind, Level: core.L2, PolicyVersion: 1, MergeApproval: true}
		if kind == "refresh" {
			decision.BaselineSHA, decision.HeadSHA = "refresh-base", head
		}
		if err := plane.AcceptReviewDecision(ctx, decision); err != nil {
			t.Fatal(err)
		}
	}
	acceptRound(1, "refresh", "refresh-head")
	if command := lastStateCommand(t, st, ctx, id); command != core.TaskReviewAccept {
		t.Fatalf("refresh round command=%s, want review.accept", command)
	}
	for _, command := range []taskops.Command{
		{Kind: core.TaskRefreshReview, NextStage: core.StageReview},
		{Kind: core.TaskDispatchStart},
	} {
		if _, err := plane.Perform(ctx, id, command); err != nil {
			t.Fatalf("%s: %v", command.Kind, err)
		}
	}
	acceptRound(2, "", gateHead)
	assertGatePendingState(t, st, ctx, id)
	openPullRequest(t, st, ctx, id, 7, gateHead)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, HeadRef: task.Branch, URL: "https://github.test/acme/app/pull/7"}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
	current, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = d.MergeAtGate(ctx, current, gateOperator)
	forge.pr.Merged, forge.pr.State, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "landed", "conveyor-app"
	if matched, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", id, forge.pr); err != nil || !matched {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
	assertGateMergedBy(t, st, ctx, id, "usr-approver")
	events, err := st.ListEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var commands []core.TaskCommand
	for _, event := range events {
		var changed struct {
			Command core.TaskCommand `json:"command"`
		}
		if event.Kind == "task.state_changed" && json.Unmarshal(event.Payload, &changed) == nil &&
			(changed.Command == core.TaskGateMerge || changed.Command == core.TaskReviewAccept) {
			commands = append(commands, changed.Command)
		}
	}
	if want := []core.TaskCommand{core.TaskReviewAccept, core.TaskGateMerge}; !reflect.DeepEqual(commands, want) {
		t.Fatalf("acceptance commands=%v, want %v (no gate.merge from the refresh round)", commands, want)
	}
}

func assertGatePendingState(t *testing.T, st store.Store, ctx context.Context, id string) {
	t.Helper()
	current, err := st.GetTask(ctx, id)
	if err != nil || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ReviewedHeadSHA != gateHead {
		t.Fatalf("gate task=%+v err=%v", current, err)
	}
}

func TestMergeAtGateConcurrentMonitorObservation(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-race-monitor")
	entered, release := make(chan struct{}), make(chan struct{})
	forge.answer = func(pr *githubtrigger.PullRequest) error {
		pr.Merged, pr.State, pr.MergeCommitSHA, pr.MergedBy = true, "closed", "landed", "conveyor-app"
		close(entered)
		forge.mu.Unlock()
		<-release
		forge.mu.Lock()
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		done <- err
	}()
	<-entered
	observed := make(chan error, 1)
	go func() {
		forge.mu.Lock()
		pr := forge.pr
		forge.mu.Unlock()
		_, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", task.ID, pr)
		observed <- err
	}()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
	assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
	if kinds := eventKinds(t, st, ctx, task.ID); countKind(kinds, "task.state_changed") == 0 || countKind(kinds, "merge.reconciled") != 0 {
		t.Fatalf("events=%v", kinds)
	}
}

func TestMergeAtGateForgeMergedByOtherActor(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-other-actor")
	forge.answer = func(pr *githubtrigger.PullRequest) error {
		pr.Merged, pr.State, pr.MergeCommitSHA, pr.MergedBy = true, "closed", "landed", "github-operator"
		return githubtrigger.StatusError(http.StatusMethodNotAllowed, errors.New("405 already merged"))
	}
	if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.Is(err, ErrGateMergeRefused) {
		t.Fatalf("err=%v", err)
	}
	assertGatePending(t, st, ctx, task.ID)
	if matched, err := d.ReconcileObservedPullRequest(store.WithActor(ctx, store.SystemActor()), "app", "acme/app", task.ID, forge.pr); err != nil || !matched {
		t.Fatalf("matched=%v err=%v", matched, err)
	}
	assertRecoveredOutside(t, st, ctx, task.ID)
}

func TestMergeAtGateDoublePost(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-double")
	var wg sync.WaitGroup
	results := make([]core.Task, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = d.MergeAtGate(ctx, task, gateOperator)
		}()
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || results[i].State != core.TaskMerged {
			t.Fatalf("post %d out=%+v err=%v", i, results[i], errs[i])
		}
	}
	kinds := eventKinds(t, st, ctx, task.ID)
	if countKind(kinds, "merge.requested") != 1 || forge.merges != 1 {
		t.Fatalf("events=%v merges=%d", kinds, forge.merges)
	}
	assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
}

func TestApproveAfterPendingGateMergeObserved(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-approve-seam")
	forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
	_, _ = d.MergeAtGate(ctx, task, gateOperator)
	forge.pr.Merged, forge.pr.State, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "landed", "conveyor-app"
	second := store.WithActor(ctx, core.Actor{ID: store.UserActorID("usr-second"), Role: core.ActorUser})
	err := d.HandleIntervention(second, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove})
	var invalid *core.ErrInvalidTransition
	if !errors.As(err, &invalid) {
		t.Fatalf("approve err=%v", err)
	}
	assertGateMergedBy(t, st, ctx, task.ID, "usr-approver")
}

// TestApproveDoesNotCreditPendingRequestAtOtherHead is the counterexample to
// crediting: a pending one-act request at the reviewed head is not credited
// when the visible merged head differs (DEC-64(7)).
func TestApproveDoesNotCreditPendingRequestAtOtherHead(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-approve-other-head")
	forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
	_, _ = d.MergeAtGate(ctx, task, gateOperator)
	forge.pr.Merged, forge.pr.State, forge.pr.HeadSHA, forge.pr.MergeCommitSHA, forge.pr.MergedBy = true, "closed", "other-head", "landed", "conveyor-app"
	second := store.WithActor(ctx, core.Actor{ID: store.UserActorID("usr-second"), Role: core.ActorUser})
	_ = d.HandleIntervention(second, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove})
	if kinds := eventKinds(t, st, ctx, task.ID); countKind(kinds, "merge.confirmed") != 0 {
		t.Fatalf("credited a merge at another head: %v", kinds)
	}
	if current, _ := st.GetTask(ctx, task.ID); current.State == core.TaskMerged {
		t.Fatalf("task merged: %+v", current)
	}
}

// Tests for the refresh started at the merge_approval gate
// (req-review-gates-evidence AC-4.2, AC-4.7; DEC-185(3);
// feature-stops-clear-themselves change 3; DEC-64(4,5)).

const movedHead = "moved-head"

// gateRefreshFixture is gateMergeFixture with the pull request head moved
// past the reviewed head.
func gateRefreshFixture(t *testing.T, id string) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge) {
	t.Helper()
	ctx, st, task, d, forge := gateMergeFixture(t, id)
	forge.pr.HeadSHA, forge.pr.BaseSHA = movedHead, "base"
	return ctx, st, task, d, forge
}

// assertGateRefreshStarted checks one started refresh of movedHead from the
// reviewed head: the task left the gate for the queue at nextStage, the
// stale pair is the reviewed head to the new head, and no approval,
// intervention, merge request, or forge merge exists.
func assertGateRefreshStarted(t *testing.T, st store.Store, ctx context.Context, id string, forge *gateForge, nextStage core.Stage) {
	t.Helper()
	current, err := st.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if current.State != core.TaskQueued || current.GateKind != "" || current.NextStage != nextStage ||
		!current.ApprovalStale || current.RefreshBaselineSHA != gateHead || current.RefreshHeadSHA != movedHead ||
		current.ReviewedHeadSHA != movedHead || current.ApprovedHeadSHA != "" {
		t.Fatalf("task=%+v", current)
	}
	if items, _ := st.ListInterventions(ctx, id); len(items) != 0 {
		t.Fatalf("interventions=%+v", items)
	}
	if approvals, _ := st.ListTaskApprovals(ctx, id); len(approvals) != 0 {
		t.Fatalf("approvals=%+v", approvals)
	}
	kinds := eventKinds(t, st, ctx, id)
	for kind, want := range map[string]int{"approval.stale": 1, "approval.bound": 0, "merge.requested": 0, "merge.confirmed": 0, "intervention.approve": 0, core.TaskApprovalEvent: 0} {
		if got := countKind(kinds, kind); got != want {
			t.Fatalf("%s=%d want %d; events=%v", kind, got, want, kinds)
		}
	}
	if stale := lastPayload(t, st, ctx, id, "approval.stale"); stale["approved_head"] != gateHead || stale["new_head"] != movedHead || stale["reason_code"] != "head-changed" || stale["gate_kind"] != string(core.GateKindMergeApproval) {
		t.Fatalf("approval.stale=%v", stale)
	}
	if command := lastStateCommand(t, st, ctx, id); command != core.TaskRefreshReview {
		t.Fatalf("state command=%s", command)
	}
	if forge.merges != 0 {
		t.Fatalf("merges=%d", forge.merges)
	}
}

// assertNoGateRefresh checks that nothing started: the task waits at the
// gate at the reviewed head, and the event count did not move.
func assertNoGateRefresh(t *testing.T, st store.Store, ctx context.Context, id string, events int) {
	t.Helper()
	assertGatePending(t, st, ctx, id)
	current, _ := st.GetTask(ctx, id)
	if current.ApprovalStale || current.ReviewedHeadSHA != gateHead {
		t.Fatalf("task=%+v", current)
	}
	if kinds := eventKinds(t, st, ctx, id); len(kinds) != events {
		t.Fatalf("appended %v", kinds[events:])
	}
}

// TestGateRefreshStartsOnceFromEachTrigger: the sweep, a check delivery, a
// push to the base branch, the merge act, and the ordinary approve each
// start one refresh of a moved head, and a repeat of the same trigger for
// the same head pair starts nothing more. The acts answer the started
// refusal with the exact message.
func TestGateRefreshStartsOnceFromEachTrigger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger func(context.Context, *Dispatcher, core.Task) error
		act     bool
	}{
		{name: "sweep", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			_, err := d.ReconcileMergeReadiness(ctx)
			return err
		}},
		{name: "check delivery", trigger: func(ctx context.Context, d *Dispatcher, task core.Task) error {
			return d.ApplyChecksDelivery(ctx, "acme/app", movedHead, []string{task.Branch})
		}},
		{name: "base push", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			return d.ApplyBasePushDelivery(ctx, "ACME/app", "refs/heads/main")
		}},
		{name: "merge act", act: true, trigger: func(ctx context.Context, d *Dispatcher, task core.Task) error {
			_, err := d.MergeAtGate(ctx, task, gateOperator)
			return err
		}},
		{name: "approve act", act: true, trigger: func(ctx context.Context, d *Dispatcher, task core.Task) error {
			return d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, task, d, forge := gateRefreshFixture(t, "gate-refresh-"+tc.name)
			err := tc.trigger(ctx, d, task)
			if tc.act {
				var notReady *ErrGateMergeNotReady
				if !errors.As(err, &notReady) || notReady.State != "STALE" || notReady.Refresh != GateRefreshStarted || err.Error() != GateRefreshStartedMessage {
					t.Fatalf("err=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			assertGateRefreshStarted(t, st, ctx, task.ID, forge, core.StageReview)
			// The refresh round reviews the new head against the reviewed
			// head and carries no seat (PR #1896 carry-forward is for
			// focused fast-forward submissions only).
			orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
			seats := 0
			for _, order := range orders {
				if order.Stage != core.StageReview {
					continue
				}
				seats++
				if order.ReviewKind != "refresh" || order.BaselineSHA != gateHead || order.HeadSHA != movedHead {
					t.Fatalf("review order=%+v", order)
				}
			}
			if seats == 0 {
				t.Fatalf("no refresh review order: %+v", orders)
			}
			// The same trigger for the same head pair starts nothing more.
			before := len(eventKinds(t, st, ctx, task.ID))
			if !tc.act {
				if err := tc.trigger(ctx, d, task); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
				t.Fatal(err)
			}
			if after := eventKinds(t, st, ctx, task.ID); len(after) != before {
				t.Fatalf("repeat appended %v", after[before:])
			}
			if now, _ := st.ListTaskWorkOrders(ctx, task.ID); len(now) != len(orders) {
				t.Fatalf("repeat orders=%d want %d", len(now), len(orders))
			}
		})
	}
}

// TestGateRefreshVerifiesFirstUnderVerifyStage: a task whose frozen verify
// stage is on leaves the gate for verification of the new head.
func TestGateRefreshVerifiesFirstUnderVerifyStage(t *testing.T) {
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	st := mergeIdentityStore{store.NewMemory()}
	id := "gate-refresh-verify"
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, NextStage: core.StageVerify,
		ReviewedHeadSHA: gateHead, MergeApproval: true, PolicyVersion: 1, CreatedAt: time.Now().UTC(), SetupContract: config.PolicyContract{VerifyStage: true}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	completeVerificationAtHead(t, st, ctx, id, gateHead)
	out, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil || out.Task.GateKind != core.GateKindMergeApproval {
		t.Fatalf("gate task=%+v err=%v", out.Task, err)
	}
	openPullRequest(t, st, ctx, id, 7, gateHead)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: movedHead, BaseSHA: "base", HeadRef: task.Branch}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	_, err = d.MergeAtGate(ctx, out.Task, gateOperator)
	var notReady *ErrGateMergeNotReady
	if !errors.As(err, &notReady) || notReady.Refresh != GateRefreshStarted {
		t.Fatalf("err=%v", err)
	}
	assertGateRefreshStarted(t, st, ctx, id, forge, core.StageVerify)
}

// TestGateRefreshReadsStartNothing: the public readiness read answers STALE
// for a moved head and starts nothing; so does every negative case of the
// gate step.
func TestGateRefreshReadsStartNothing(t *testing.T) {
	ctx, st, task, d, forge := gateRefreshFixture(t, "gate-refresh-read")
	before := len(eventKinds(t, st, ctx, task.ID))
	for range 2 {
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "STALE" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
	}
	assertNoGateRefresh(t, st, ctx, task.ID, before)
	if forge.merges != 0 {
		t.Fatalf("merges=%d", forge.merges)
	}

	for _, tc := range []struct {
		name    string
		pr      func(*githubtrigger.PullRequest)
		trigger func(context.Context, *Dispatcher, core.Task) error
	}{
		{name: "same head", pr: func(pr *githubtrigger.PullRequest) { pr.HeadSHA = gateHead }},
		{name: "conflict at the reviewed head", pr: func(pr *githubtrigger.PullRequest) { pr.HeadSHA, pr.Mergeable = gateHead, "CONFLICTING" }},
		{name: "unavailable head", pr: func(pr *githubtrigger.PullRequest) { pr.HeadSHA = "" }},
		{name: "push to another branch", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			return d.ApplyBasePushDelivery(ctx, "acme/app", "refs/heads/release")
		}},
		{name: "push to a tag", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			return d.ApplyBasePushDelivery(ctx, "acme/app", "refs/tags/main")
		}},
		{name: "push to another repository", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			return d.ApplyBasePushDelivery(ctx, "acme/other", "refs/heads/main")
		}},
		{name: "check of another commit and branch", trigger: func(ctx context.Context, d *Dispatcher, _ core.Task) error {
			return d.ApplyChecksDelivery(ctx, "acme/app", "unrelated", []string{"other-branch"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, task, d, forge := gateRefreshFixture(t, "gate-refresh-none-"+tc.name)
			if tc.pr != nil {
				tc.pr(&forge.pr)
			}
			before := len(eventKinds(t, st, ctx, task.ID))
			trigger := tc.trigger
			if trigger == nil {
				trigger = func(ctx context.Context, d *Dispatcher, _ core.Task) error {
					_, err := d.ReconcileMergeReadiness(ctx)
					return err
				}
			}
			if err := trigger(ctx, d, task); err != nil {
				t.Fatal(err)
			}
			assertNoGateRefresh(t, st, ctx, task.ID, before)
			// A conflict at the gate starts no fix (DEC-64(4)).
			if orders, _ := st.ListTaskWorkOrders(ctx, task.ID); len(orders) != 0 {
				t.Fatalf("orders=%+v", orders)
			}
		})
	}
}

// TestGateRefreshMovedHeadOutranksConflict: a moved head that also
// conflicts starts the refresh and no conflict fix.
func TestGateRefreshMovedHeadOutranksConflict(t *testing.T) {
	ctx, st, task, d, forge := gateRefreshFixture(t, "gate-refresh-conflict")
	forge.pr.Mergeable = "CONFLICTING"
	if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	assertGateRefreshStarted(t, st, ctx, task.ID, forge, core.StageReview)
	orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
	for _, order := range orders {
		if order.Stage == core.StageImplement || order.ReasonCode == "merge-conflict" {
			t.Fatalf("conflict fix order=%+v", order)
		}
	}
	if n := countKind(eventKinds(t, st, ctx, task.ID), "merge.blocked"); n != 0 {
		t.Fatalf("merge.blocked=%d", n)
	}
}

// TestGateRefreshLeavesOtherGatesAndActiveFixes: a task at another gate and
// a gate task whose conflict-fix order is active start nothing.
func TestGateRefreshLeavesOtherGatesAndActiveFixes(t *testing.T) {
	t.Run("plan approval gate", func(t *testing.T) {
		ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
		st := mergeIdentityStore{store.NewMemory()}
		id := "gate-refresh-plan"
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, NextStage: core.StageSpec,
			ReviewedHeadSHA: gateHead, MergeApproval: true, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		d := newForgeDispatcher(st)
		forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: movedHead, BaseSHA: "base", HeadRef: "conveyor/" + id}}
		d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
		before := len(eventKinds(t, st, ctx, id))
		if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
			t.Fatal(err)
		}
		if err := d.ApplyBasePushDelivery(ctx, "acme/app", "refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		current, _ := st.GetTask(ctx, id)
		if current.GateKind != core.GateKindPlanApproval || current.ApprovalStale || len(eventKinds(t, st, ctx, id)) != before {
			t.Fatalf("task=%+v", current)
		}
	})
	t.Run("active conflict fix", func(t *testing.T) {
		ctx, st, task, d, _ := gateRefreshFixture(t, "gate-refresh-fixing")
		job := core.Job{ID: task.ID + "-fix", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict"}); err != nil {
			t.Fatal(err)
		}
		before := len(eventKinds(t, st, ctx, task.ID))
		if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		var notReady *ErrGateMergeNotReady
		if !errors.As(err, &notReady) || notReady.State != "UNKNOWN" || notReady.Refresh != "" {
			t.Fatalf("err=%v", err)
		}
		assertNoGateRefresh(t, st, ctx, task.ID, before)
		// The ordinary approve act on the moved head refuses as UNKNOWN,
		// which the intervention route answers with 409. It binds no old
		// head, records no approval or intervention, and starts no
		// competing refresh while the fix keeps control
		// (req-review-gates-evidence AC-4.7).
		err = d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
		notReady = nil
		if !errors.As(err, &notReady) || notReady.State != "UNKNOWN" || notReady.Refresh != "" {
			t.Fatalf("approve err=%v", err)
		}
		assertNoGateRefresh(t, st, ctx, task.ID, before)
		current, _ := st.GetTask(ctx, task.ID)
		if current.ApprovedHeadSHA != "" || current.RefreshHeadSHA != "" {
			t.Fatalf("task=%+v", current)
		}
		if items, _ := st.ListInterventions(ctx, task.ID); len(items) != 0 {
			t.Fatalf("interventions=%+v", items)
		}
		if approvals, _ := st.ListTaskApprovals(ctx, task.ID); len(approvals) != 0 {
			t.Fatalf("approvals=%+v", approvals)
		}
		orders, _ := st.ListTaskWorkOrders(ctx, task.ID)
		if len(orders) != 1 || orders[0].ID != job.ID || orders[0].State != core.WorkOrderQueued {
			t.Fatalf("orders=%+v", orders)
		}
	})
}

// TestGateRefreshSkipUnderFrozenNone: a frozen refresh scope none skips as
// clean-update. The reviewed head moves, the task stays at the gate with no
// approved head, stale mark, or review order, and the act answers the skip
// message. A repeat starts nothing.
func TestGateRefreshSkipUnderFrozenNone(t *testing.T) {
	ctx, st, id, out, d := gateSkipFixture(t, "gate-refresh-none")
	_, err := d.MergeAtGate(ctx, out, gateOperator)
	var notReady *ErrGateMergeNotReady
	if !errors.As(err, &notReady) || notReady.State != "STALE" || notReady.Refresh != GateRefreshSkipped || err.Error() != GateRefreshSkippedMessage {
		t.Fatalf("err=%v", err)
	}
	current, _ := st.GetTask(ctx, id)
	if current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ReviewedHeadSHA != movedHead ||
		current.ApprovedHeadSHA != "" || current.ApprovalStale || current.RefreshHeadSHA != "" {
		t.Fatalf("task=%+v", current)
	}
	if skipped := lastPayload(t, st, ctx, id, "review.refresh_skipped"); skipped["approved_head"] != gateHead || skipped["new_head"] != movedHead || skipped["reason_code"] != "clean-update" {
		t.Fatalf("review.refresh_skipped=%v", skipped)
	}
	kinds := eventKinds(t, st, ctx, id)
	if countKind(kinds, "approval.stale") != 0 || countKind(kinds, "intervention.approve") != 0 || countKind(kinds, "merge.requested") != 0 {
		t.Fatalf("events=%v", kinds)
	}
	if orders, _ := st.ListTaskWorkOrders(ctx, id); len(orders) != 0 {
		t.Fatalf("orders=%+v", orders)
	}
	// The gate now offers the new head: the next act merges it at that head.
	before := len(kinds)
	if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	if len(eventKinds(t, st, ctx, id)) != before {
		t.Fatalf("repeat appended events")
	}
	if readiness, err := d.ReadMergeReadiness(ctx, current); err != nil || readiness.State != "MERGEABLE" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
}

// gateSkipFixture is a task at the merge_approval gate at gateHead under a
// frozen refresh scope none, with its pull request moved to movedHead.
func gateSkipFixture(t *testing.T, id string) (context.Context, store.Store, string, core.Task, *Dispatcher) {
	t.Helper()
	ctx := store.WithActor(forgeReconcileCtx(), gateOperator)
	st := mergeIdentityStore{store.NewMemory()}
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, NextStage: core.StageReview,
		ReviewedHeadSHA: gateHead, MergeApproval: true, PolicyVersion: 1, CreatedAt: time.Now().UTC(), SetupContract: config.PolicyContract{RefreshReview: config.RefreshReviewNone}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	out, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, id, 7, gateHead)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: movedHead, BaseSHA: "base", HeadRef: task.Branch}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	return ctx, st, id, out.Task, d
}

// TestGateRefreshSkipSweepCountsOnce: a sweep whose clean-update skip moves
// only the reviewed head counts that task once, and a repeat sweep counts
// nothing (req-review-gates-evidence AC-4.7).
func TestGateRefreshSkipSweepCountsOnce(t *testing.T) {
	ctx, st, id, _, d := gateSkipFixture(t, "gate-refresh-none-sweep")
	n, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || n != 1 {
		t.Fatalf("first sweep n=%d err=%v", n, err)
	}
	current, _ := st.GetTask(ctx, id)
	if current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ReviewedHeadSHA != movedHead {
		t.Fatalf("task=%+v", current)
	}
	if n, err = d.ReconcileMergeReadiness(ctx); err != nil || n != 0 {
		t.Fatalf("repeat sweep n=%d err=%v", n, err)
	}
}

// TestGateMergeAtTheReviewedHeadStillPinsIt: a same-head merge act still
// sends the reviewed head as the expected head (DEC-64(5)).
func TestGateMergeAtTheReviewedHeadStillPinsIt(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-refresh-same-head")
	out, err := d.MergeAtGate(ctx, task, gateOperator)
	if err != nil || out.State != core.TaskMerged || forge.merges != 1 {
		t.Fatalf("out=%+v err=%v merges=%d", out, err, forge.merges)
	}
	if n := countKind(eventKinds(t, st, ctx, task.ID), "approval.stale"); n != 0 {
		t.Fatalf("approval.stale=%d", n)
	}
}

// TestGateRefreshUnderEnforceClearsApprovalsAndOpensTheHeadRiskOrder: under
// enforce a moved head at the gate opens the new head's risk order before
// any round, and an approval recorded at the old head no longer counts
// (req-risk-based-review AC-5.8; DEC-185(3)).
func TestGateRefreshUnderEnforceClearsApprovalsAndOpensTheHeadRiskOrder(t *testing.T) {
	ctx, st, task, d, forge := riskGateFixture(t, "gate-refresh-enforce", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 2})
	d.ReviewChangedPaths = func(context.Context, *config.Config, core.Task) ([]string, error) {
		return []string{"internal/app.go"}, nil
	}
	d.DiscoverRiskDeclaration = func(context.Context, string, string) riskpolicy.DeclarationInput {
		return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
	}
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	other := core.Actor{ID: store.UserActorID("usr-person-1"), Role: core.ActorUser}
	if _, err := d.RecordApproval(ctx, task, other, gateHead); err == nil {
		t.Fatal("one approval met a requirement of two")
	}
	if approvals, _ := st.ListTaskApprovals(ctx, task.ID); len(approvals) != 1 {
		t.Fatalf("approvals=%+v", approvals)
	}
	forge.pr.HeadSHA, forge.pr.BaseSHA = movedHead, strings.Repeat("c", 40)
	if _, err := d.ReconcileMergeReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	current, _ := st.GetTask(ctx, task.ID)
	if current.State != core.TaskQueued || !current.ApprovalStale || current.RefreshHeadSHA != movedHead || current.ApprovedHeadSHA != "" {
		t.Fatalf("task=%+v", current)
	}
	orders, err := st.ListTaskRiskOrders(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	opened := false
	for _, order := range orders {
		opened = opened || order.Subject.HeadSHA == movedHead
	}
	if !opened {
		t.Fatalf("risk orders=%+v, want one for the new head", orders)
	}
	// The round waits for the risk order: no review seat opened yet.
	work, _ := st.ListTaskWorkOrders(ctx, task.ID)
	for _, order := range work {
		if order.Stage == core.StageReview && order.ReviewKind == "refresh" {
			t.Fatalf("refresh seat opened before the risk order: %+v", order)
		}
	}
	evaluation, err := d.EvaluateApprovals(ctx, current, "")
	if err != nil {
		t.Fatal(err)
	}
	if evaluation.Head != movedHead || evaluation.Status.Recorded != 0 || evaluation.Status.Satisfied {
		t.Fatalf("evaluation=%+v", evaluation)
	}
}
