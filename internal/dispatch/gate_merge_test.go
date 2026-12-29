package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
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

// TestBackgroundPairBasePush: a push to a base branch reads each approved task
// on exactly that branch of that repository, gate on or off, and starts the one
// fix of a conflict. A task at the merge gate keeps its gate step. A task held
// for a person's approval gets the fix and no merge. A repeated delivery starts nothing.
func TestBackgroundPairBasePush(t *testing.T) {
	approved := func(gate backgroundPairGate, mergeable, head string) func(*testing.T) *backgroundPairFixture {
		return func(t *testing.T) *backgroundPairFixture {
			f := newBackgroundPairFixture()
			f.seed(t, "pushed", gate)
			f.answer("pushed", mergeable, head)
			return f
		}
	}
	atGate := func(head string) func(*testing.T) *backgroundPairFixture {
		return func(t *testing.T) *backgroundPairFixture {
			f := newBackgroundPairFixture()
			enterMergeGate(t, f.raw, f.ctx, "pushed", backgroundPairHead, "", true)
			f.answer("pushed", "CONFLICTING", head)
			return f
		}
	}
	enforced := func(tier riskpolicy.Tier, mergeable string) func(*testing.T) *backgroundPairFixture {
		return func(t *testing.T) *backgroundPairFixture {
			ctx, st, _, d, _ := riskApprovedTask(t, "pushed", riskMergeCase{riskpolicy.ModeEnforce, tier, 0})
			f := wrapBackgroundPair(ctx, st, d)
			f.answer("pushed", mergeable, gateHead)
			return f
		}
	}
	held := func(mergeable, head string, edit ...func(*core.Task)) func(*testing.T) *backgroundPairFixture {
		return func(t *testing.T) *backgroundPairFixture {
			f := newBackgroundPairFixture()
			f.seedHeld(t, "pushed", edit...)
			f.answer("pushed", mergeable, head)
			return f
		}
	}
	unbound := func(task *core.Task) { task.ApprovedHeadSHA = "" }
	fixed := func(head string) func(*testing.T, *backgroundPairFixture) {
		return func(t *testing.T, f *backgroundPairFixture) { f.requireFix(t, "pushed", head) }
	}
	merged := func(t *testing.T, f *backgroundPairFixture) {
		if current, err := f.raw.GetTask(f.ctx, "pushed"); err != nil || current.State != core.TaskMerged {
			t.Fatalf("task=%+v err=%v", current, err)
		}
	}
	read := backgroundPairReadSteps("pushed")
	for _, tc := range []struct {
		name  string
		setup func(*testing.T) *backgroundPairFixture
		// steps are what the push does first, and exact states that it does
		// nothing more. again is what the repeated push does.
		steps []string
		exact bool
		again []string
		// check judges the task; nil means that the push changed nothing.
		check func(*testing.T, *backgroundPairFixture)
	}{
		{name: "gate on, conflict", setup: approved(backgroundPairOn, "CONFLICTING", backgroundPairHead), steps: backgroundPairFixSteps("pushed"), exact: true, check: fixed(backgroundPairHead)},
		{name: "gate on, conflict at a moved head", setup: approved(backgroundPairOn, "CONFLICTING", movedHead), steps: backgroundPairFixSteps("pushed"), exact: true, check: fixed(movedHead)},
		{name: "gate on, mergeable", setup: approved(backgroundPairOn, "MERGEABLE", backgroundPairHead), steps: read, exact: true, again: read},
		{name: "gate off, conflict", setup: approved(backgroundPairOff, "CONFLICTING", backgroundPairHead), steps: backgroundPairFixSteps("pushed"), exact: true, check: fixed(backgroundPairHead)},
		{name: "gate off, green", setup: approved(backgroundPairOff, "MERGEABLE", backgroundPairHead), steps: append(slices.Clone(read), "checks "+backgroundPairHead, "merge.requested pushed", "merge pushed"), check: merged},
		{name: "at the gate, conflict", setup: atGate(backgroundPairHead), steps: read, exact: true, again: read},
		{name: "at the gate, conflict at a moved head", setup: atGate(movedHead), steps: read, check: func(t *testing.T, f *backgroundPairFixture) {
			all := gateProofRead(t, f.raw, f.ctx, "pushed")
			if all.Task.State != core.TaskQueued || all.Task.NextStage != core.StageReview || all.Task.RefreshHeadSHA != movedHead || len(all.payloads(t, "approval.stale")) != 1 || len(all.payloads(t, "merge.blocked")) != 0 {
				t.Fatalf("task=%s events=%+v", all.TaskText, all.Events)
			}
			for _, order := range all.Orders {
				if order.Stage != core.StageReview {
					t.Fatalf("orders=%s, want review alone", all.OrdersText)
				}
			}
		}},
		{name: "held for a person, green", setup: held("MERGEABLE", backgroundPairHead), steps: read, exact: true, again: read},
		{name: "held for a person, green at a moved head", setup: held("MERGEABLE", movedHead), steps: read, exact: true, again: read},
		{name: "held for a person, unknown", setup: held("UNKNOWN", backgroundPairHead), steps: read, exact: true, again: read},
		{name: "held for a person, conflict", setup: held("CONFLICTING", backgroundPairHead), steps: backgroundPairFixSteps("pushed"), exact: true, check: fixed(backgroundPairHead)},
		{name: "held for a person, conflict at a moved head", setup: held("CONFLICTING", movedHead), steps: backgroundPairFixSteps("pushed"), exact: true, check: fixed(movedHead)},
		{name: "held for a person, no approved commit", setup: held("CONFLICTING", backgroundPairHead, unbound), steps: read, exact: true, again: read},
		{name: "enforced, no person needed", setup: enforced(riskpolicy.TierLow, "MERGEABLE"), steps: append(slices.Clone(read), "checks "+gateHead), check: merged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.setup(t)
			f.d.Cfg.Repos = append(f.d.Cfg.Repos, config.Repo{Name: "other", GitHub: "acme/other"})
			f.seed(t, "other-base", backgroundPairOn, func(task *core.Task) { task.BaseBranch = "main-old" })
			f.seed(t, "other-repository", backgroundPairOn, func(task *core.Task) { task.Repo = "other" })
			f.answer("other-base", "CONFLICTING", backgroundPairHead)
			f.answer("other-repository", "CONFLICTING", backgroundPairHead)
			f.take()
			push := func(repository, ref, local string) []string {
				t.Helper()
				f.filters = nil
				if err := f.d.ApplyBasePushDelivery(f.ctx, repository, ref); err != nil {
					t.Error(err)
				}
				want := []store.TaskFilter{{States: []core.TaskState{core.TaskApproved, core.TaskAwaiting}, Repositories: []string{local}}}
				if !reflect.DeepEqual(f.filters, want) {
					t.Errorf("filters=%+v, want %+v", f.filters, want)
				}
				return f.take()
			}
			others := f.record(t, "other-base", "other-repository")
			before := f.record(t, "pushed")
			steps := push("ACME/App", "refs/heads/main", "app")
			if !tc.exact && len(steps) > len(tc.steps) {
				for _, step := range steps[len(tc.steps):] {
					if strings.HasPrefix(step, "create ") || strings.HasPrefix(step, "bind ") || strings.Contains(step, "other-") {
						t.Fatalf("steps=%v", steps)
					}
				}
				steps = steps[:len(tc.steps)]
			}
			requireBackgroundPairSteps(t, steps, tc.steps...)
			if tc.check == nil {
				f.requireUnchanged(t, before, "pushed")
			} else {
				tc.check(t, f)
			}
			before = f.record(t, "pushed")
			requireBackgroundPairSteps(t, push("acme/app", "refs/heads/main", "app"), tc.again...)
			f.requireUnchanged(t, before, "pushed")
			f.requireUnchanged(t, others, "other-base", "other-repository")
			// Their own pushes do reach the two other tasks.
			requireBackgroundPairSteps(t, push("acme/app", "refs/heads/main-old", "app"), backgroundPairFixSteps("other-base")...)
			f.requireFix(t, "other-base", backgroundPairHead)
			steps = push("acme/other", "refs/heads/main", "other")
			requireBackgroundPairSteps(t, steps, "ask other-repository", "lock other-repository", "read acme/other other-repository", "merge.blocked other-repository", "create other-repository")
			// Their repeated pushes start nothing more.
			others = f.record(t, "other-base", "other-repository")
			requireBackgroundPairSteps(t, push("acme/app", "refs/heads/main-old", "app"))
			requireBackgroundPairSteps(t, push("acme/other", "refs/heads/main", "other"))
			f.requireUnchanged(t, others, "other-base", "other-repository")
			f.requireUnchanged(t, before, "pushed")
			f.requireSpies(t)
		})
	}
}

// TestBackgroundPairHeld: while an automatic merge waits for a person's
// approval, every automatic read repairs a conflict as it does without the
// hold, once, and ends an open episode when GitHub reports the pull request
// mergeable. It reads no checks and requests no merge. The hold changes nothing
// for a task at the merge gate, for an open fix, or for a closed pull request.
func TestBackgroundPairHeld(t *testing.T) {
	reads := append(backgroundPairTriggers(), backgroundPairTrigger{"after an approval", func(f *backgroundPairFixture, tasks ...core.Task) error {
		// The caller of this merge logs a hold, and a task that left approved.
		err := f.d.MergeApprovedTaskAutomatically(f.ctx, tasks[0])
		if errors.Is(err, errMergeIneligible) {
			return nil
		}
		return err
	}})
	for _, read := range reads {
		t.Run(read.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			startupPRProcessLog(t, &lines{})
			task := f.seedHeld(t, "held")
			run := func() {
				t.Helper()
				if err := read.run(f, task); err != nil && !strings.Contains(err.Error(), "order creation unavailable") {
					t.Fatal(err)
				}
			}
			f.answer(task.ID, "MERGEABLE", movedHead)
			before := f.record(t, task.ID)
			run()
			requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
			f.requireUnchanged(t, before, task.ID)

			// Three failed creations spend the budget of the episode.
			f.createErr = func(string) error { return errors.New("order creation unavailable") }
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			for range 3 {
				run()
				f.advance(time.Hour)
			}
			f.createErr = nil
			f.take()
			before = f.record(t, task.ID)
			run()
			requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
			f.requireUnchanged(t, before, task.ID)
			if blocked := gateProofCount(t, f.raw, f.ctx, task.ID, "merge.blocked"); blocked != 1 {
				t.Fatalf("merge.blocked=%d, want 1", blocked)
			}

			f.answer(task.ID, "MERGEABLE", movedHead)
			run()
			if steps, want := f.take(), append(backgroundPairReadSteps(task.ID), "merge.conflict_cleared "+task.ID); !slices.Equal(steps, want) {
				t.Errorf("steps=%v, want %v", steps, want)
			}
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			run()
			requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(task.ID)...)
			all := gateProofRead(t, f.raw, f.ctx, task.ID)
			if all.Task.State != core.TaskQueued || all.Task.ApprovedHeadSHA != backgroundPairHead || len(all.Orders) != 1 || all.Orders[0].BaselineSHA != backgroundPairHead {
				t.Fatalf("task=%s orders=%s", all.TaskText, all.OrdersText)
			}
			before = f.record(t, task.ID)
			run()
			f.requireUnchanged(t, before, task.ID)
			f.requireSpies(t)
		})
	}
	t.Run("nothing else starts a fix", func(t *testing.T) {
		f := newBackgroundPairFixture()
		open := f.seedHeld(t, "open-fix")
		f.seedActiveFix(t, open.ID, false)
		closed := f.seedHeld(t, "closed")
		for _, id := range []string{open.ID, closed.ID} {
			f.answer(id, "CONFLICTING", movedHead)
		}
		pr := f.pulls[closed.Branch]
		pr.State = "closed"
		f.pulls[closed.Branch] = pr
		_, st, atGate, _, _ := riskGateFixture(t, "at-gate", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
		g := wrapBackgroundPair(f.ctx, st, newForgeDispatcher(st))
		g.answer(atGate.ID, "CONFLICTING", gateHead)
		control := f.seedHeld(t, "conflict")
		f.answer(control.ID, "CONFLICTING", backgroundPairHead)

		before, gate := f.record(t, open.ID, closed.ID), g.record(t, atGate.ID)
		for _, fixture := range []*backgroundPairFixture{f, g} {
			if err := fixture.d.ApplyBasePushDelivery(f.ctx, "acme/app", "refs/heads/main"); err != nil {
				t.Fatal(err)
			}
		}
		requireBackgroundPairSteps(t, f.take(), slices.Concat(backgroundPairReadSteps(open.ID), backgroundPairReadSteps(closed.ID), backgroundPairFixSteps(control.ID))...)
		requireBackgroundPairSteps(t, g.take(), backgroundPairReadSteps(atGate.ID)...)
		f.requireUnchanged(t, before, open.ID, closed.ID)
		g.requireUnchanged(t, gate, atGate.ID)
		f.requireFix(t, control.ID, backgroundPairHead)
	})
}

// TestBackgroundPairOtherPullRequest: a delivery that finds a merged pull
// request completes the task only when Conveyor recorded that pull request for
// the task in this repository and it came from the task's branch. The same
// commit merged by another pull request changes nothing. The recorded one
// merged at another head still records its mismatch, once. A person's read and
// the automatic merge after an approval compare only the head.
func TestBackgroundPairOtherPullRequest(t *testing.T) {
	const recorded = 7
	seeds := []struct {
		name string
		seed func(*testing.T, *backgroundPairFixture)
	}{
		{"gate on", func(t *testing.T, f *backgroundPairFixture) { f.seed(t, "landed", backgroundPairOn) }},
		{"gate off", func(t *testing.T, f *backgroundPairFixture) { f.seed(t, "landed", backgroundPairOff) }},
		{"held for a person", func(t *testing.T, f *backgroundPairFixture) { f.seedHeld(t, "landed") }},
		{"at the gate", func(t *testing.T, f *backgroundPairFixture) {
			enterMergeGate(t, f.raw, f.ctx, "landed", backgroundPairHead, "", true)
		}},
	}
	for _, seeded := range seeds {
		for _, trigger := range backgroundPairTriggers()[1:] {
			t.Run(seeded.name+"/"+trigger.name, func(t *testing.T) {
				for _, tc := range []struct {
					name       string
					repository string
					number     int
					head, ref  string
					merged     bool
					mismatch   int
				}{
					{name: "recorded", repository: "acme/app", number: recorded, head: backgroundPairHead, ref: "conveyor/landed", merged: true},
					{name: "another number", repository: "acme/app", number: 8, head: backgroundPairHead, ref: "conveyor/landed"},
					{name: "another branch", repository: "acme/app", number: recorded, head: backgroundPairHead, ref: "conveyor/renamed"},
					{name: "recorded in another repository", repository: "acme/other", number: recorded, head: backgroundPairHead, ref: "conveyor/landed"},
					{name: "another number and head", repository: "acme/app", number: 8, head: movedHead, ref: "conveyor/landed"},
					{name: "recorded at another head", repository: "acme/app", number: recorded, head: movedHead, ref: "conveyor/landed", mismatch: 1},
				} {
					f, standard := newBackgroundPairFixture(), &lines{}
					startupPRProcessLog(t, standard)
					seeded.seed(t, f)
					if err := f.raw.AppendEvent(f.ctx, core.Event{TaskID: "landed", Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": tc.repository, "number": recorded, "head_sha": backgroundPairHead})}); err != nil {
						t.Fatal(err)
					}
					task, err := f.raw.GetTask(f.ctx, "landed")
					if err != nil {
						t.Fatal(err)
					}
					f.answerMerged("landed", tc.number, tc.head, tc.ref)
					before := f.record(t, "landed")
					for range 2 {
						if err := trigger.run(f, task); err != nil {
							t.Fatalf("%s: %v", tc.name, err)
						}
					}
					all := gateProofRead(t, f.raw, f.ctx, "landed")
					if (all.Task.State == core.TaskMerged) != tc.merged {
						t.Errorf("%s: state=%s, want merged=%t", tc.name, all.Task.State, tc.merged)
					}
					if !tc.merged && tc.mismatch == 0 {
						if after := f.record(t, "landed"); after != before {
							t.Errorf("%s: the record changed:\n%s", tc.name, after)
						}
						if logged := standard.matching("is not the recorded pull request"); len(logged) != 2 {
							t.Errorf("%s: log lines=%v", tc.name, logged)
						}
					}
					if failed := all.payloads(t, "merge.failed"); len(failed) != tc.mismatch || tc.mismatch == 1 && failed[0]["reason_code"] != "merged_head_mismatch" {
						t.Errorf("%s: merge.failed=%v, want %d", tc.name, failed, tc.mismatch)
					}
				}
			})
		}
	}
	for name, complete := range map[string]func(*backgroundPairFixture, core.Task) error{
		"person's read": func(f *backgroundPairFixture, task core.Task) error {
			_, err := f.d.ReadMergeReadiness(f.ctx, task)
			return err
		},
		"after an approval": func(f *backgroundPairFixture, task core.Task) error {
			return f.d.MergeApprovedTaskAutomatically(f.ctx, task)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			task := f.seed(t, "landed", backgroundPairOff)
			openPullRequest(t, f.raw, f.ctx, task.ID, recorded, backgroundPairHead)
			f.answerMerged(task.ID, 8, backgroundPairHead, task.Branch)
			if err := complete(f, task); err != nil {
				t.Fatal(err)
			}
			if current, err := f.raw.GetTask(f.ctx, task.ID); err != nil || current.State != core.TaskMerged {
				t.Fatalf("task=%+v err=%v", current, err)
			}
		})
	}
}

// TestBackgroundPairPushErrors: a failure on one approved task does not keep a
// push from the others. The transient failures come back joined, each with its
// task, a permanent one is only logged, and a cancelled delivery stops before
// the next task.
func TestBackgroundPairPushErrors(t *testing.T) {
	transient := func(text string) error { return githubtrigger.StatusError(http.StatusBadGateway, errors.New(text)) }
	push := func(f *backgroundPairFixture, ctx context.Context) error {
		return f.d.ApplyBasePushDelivery(ctx, "acme/app", "refs/heads/main")
	}
	setup := func(t *testing.T, ids ...string) (*backgroundPairFixture, *lines) {
		f, standard := newBackgroundPairFixture(), &lines{}
		startupPRProcessLog(t, standard)
		for _, id := range ids {
			f.seed(t, id, backgroundPairOn)
			f.answer(id, "CONFLICTING", backgroundPairHead)
		}
		return f, standard
	}
	joined := func(err error) []error {
		if many, ok := err.(interface{ Unwrap() []error }); ok {
			return many.Unwrap()
		}
		return nil
	}

	t.Run("the others still apply", func(t *testing.T) {
		f, _ := setup(t, "first", "second")
		cause := transient("bad gateway")
		f.failRead("first", cause)
		before := f.record(t, "first")
		err := push(f, f.ctx)
		requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps("first"), backgroundPairFixSteps("second")...)...)
		f.requireFix(t, "second", backgroundPairHead)
		f.requireUnchanged(t, before, "first")
		if parts := joined(err); len(parts) != 1 || !strings.HasPrefix(parts[0].Error(), "task first: ") || !errors.Is(err, cause) || !retryableMergeError(err) {
			t.Fatalf("err=%v, want the first task's read failure alone", err)
		}
		// The retried delivery reads what is left to do.
		f.failRead("first", nil)
		before = f.record(t, "second")
		if err = push(f, f.ctx); err != nil {
			t.Fatal(err)
		}
		requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps("first")...)
		f.requireFix(t, "first", backgroundPairHead)
		f.requireUnchanged(t, before, "second")
		f.requireSpies(t)
	})

	t.Run("only transient failures are joined", func(t *testing.T) {
		f, standard := setup(t, "first", "missing", "third")
		one, three := transient("bad gateway one"), transient("bad gateway three")
		f.failRead("first", one)
		f.failRead("missing", githubtrigger.ErrPullRequestNotFound)
		f.failRead("third", three)
		err := push(f, f.ctx)
		requireBackgroundPairSteps(t, f.take(), slices.Concat(backgroundPairReadSteps("first"), backgroundPairReadSteps("missing"), backgroundPairReadSteps("third"))...)
		parts := joined(err)
		if len(parts) != 2 || !strings.HasPrefix(parts[0].Error(), "task first: ") || !errors.Is(parts[0], one) ||
			!strings.HasPrefix(parts[1].Error(), "task third: ") || !errors.Is(parts[1], three) || errors.Is(err, githubtrigger.ErrPullRequestNotFound) {
			t.Fatalf("joined=%v", parts)
		}
		for _, id := range []string{"first", "missing", "third"} {
			if logged := standard.matching("[task " + id + "] base push: "); len(logged) != 1 {
				t.Fatalf("%s log lines=%v", id, logged)
			}
		}
	})

	t.Run("a cancelled delivery stops", func(t *testing.T) {
		f, _ := setup(t, "first", "second")
		cause := transient("bad gateway")
		f.failRead("first", cause)
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		f.afterLock = func(string) { cancel() }
		before := f.record(t, "first", "second")
		if err := push(f, ctx); err != context.Canceled {
			t.Fatalf("err=%v, want the cancellation alone", err)
		}
		requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps("first")...)
		f.requireUnchanged(t, before, "first", "second")
		// Without the cancellation the same push reaches the second task.
		f.afterLock = nil
		if err := push(f, f.ctx); !errors.Is(err, cause) {
			t.Fatalf("err=%v", err)
		}
		requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps("first"), backgroundPairFixSteps("second")...)...)
	})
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

// Tests for the act's locked pull request read, the commit trailer, and the
// credit of the latest merge request (DEC-271; DEC-272;
// component-submission-merge rules 4 to 6 and 10; req-delivery-and-forge
// AC-3.4).

// gateProofRecord is what one task has recorded. Each Text is the JSON of its
// list or task, taken at the read, so a later change through a value that the
// read shares with the store still shows.
type gateProofRecord struct {
	Task                                                   core.Task
	Orders                                                 []core.WorkOrder
	Approvals                                              []core.TaskApproval
	Interventions                                          []core.Intervention
	Events                                                 []core.Event
	TaskText, OrdersText, ApprovalsText, InterventionsText string
}

func gateProofRead(t *testing.T, st store.Store, ctx context.Context, id string) gateProofRecord {
	t.Helper()
	var record gateProofRecord
	var err error
	if record.Task, err = st.GetTask(ctx, id); err != nil {
		t.Fatal(err)
	}
	if record.Orders, err = st.ListTaskWorkOrders(ctx, id); err != nil {
		t.Fatal(err)
	}
	if record.Approvals, err = st.ListTaskApprovals(ctx, id); err != nil {
		t.Fatal(err)
	}
	if record.Interventions, err = st.ListInterventions(ctx, id); err != nil {
		t.Fatal(err)
	}
	if record.Events, err = st.ListEvents(ctx, id); err != nil {
		t.Fatal(err)
	}
	text := func(value any) string {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	record.TaskText, record.OrdersText = text(record.Task), text(record.Orders)
	record.ApprovalsText, record.InterventionsText = text(record.Approvals), text(record.Interventions)
	return record
}

func gateProofSame(before, after any, beforeText, afterText string) bool {
	return reflect.DeepEqual(before, after) && beforeText == afterText
}

func gateProofCount(t *testing.T, st store.Store, ctx context.Context, id, kind string) int {
	t.Helper()
	count, err := st.CountEvents(ctx, id, kind)
	if err != nil {
		t.Fatal(err)
	}
	return count
}

// payloads returns the decoded payloads of the recorded events of kind, in
// order.
func (r gateProofRecord) payloads(t *testing.T, kind string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, event := range r.Events {
		if event.Kind != kind {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("%s payload: %v", kind, err)
		}
		out = append(out, payload)
	}
	return out
}

// commands counts the recorded state changes that command made.
func (r gateProofRecord) commands(t *testing.T, command core.TaskCommand) int {
	t.Helper()
	count := 0
	for _, payload := range r.payloads(t, "task.state_changed") {
		if payload["command"] == string(command) {
			count++
		}
	}
	return count
}

// gateProofStep is one step of a merge act: the task lock, a pull request
// read, a merge request, or the unlock.
type gateProofStep struct {
	Step, Task, Head, Mergeable string
	PR                          int
}

type gateProofTrace struct {
	mu    sync.Mutex
	steps []gateProofStep
}

func (r *gateProofTrace) add(step gateProofStep) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = append(r.steps, step)
}

func (r *gateProofTrace) all() []gateProofStep {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gateProofStep(nil), r.steps...)
}

// gateProofLockStore records when the task lock is taken and released. The
// lock itself is the wrapped store's.
type gateProofLockStore struct {
	mergeIdentityStore
	trace *gateProofTrace
}

func (s gateProofLockStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	err := s.mergeIdentityStore.WithTaskSideEffectLock(ctx, taskID, func(lockedCtx context.Context) error {
		s.trace.add(gateProofStep{Step: "lock", Task: taskID})
		return fn(lockedCtx)
	})
	s.trace.add(gateProofStep{Step: "unlock", Task: taskID})
	return err
}

// gateProofLockedFixture is gateMergeFixture whose lock, pull request reads,
// and merge requests all record in one trace.
func gateProofLockedFixture(t *testing.T, id string) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge, *gateProofTrace) {
	t.Helper()
	ctx, st, task, d, forge := gateMergeFixture(t, id)
	trace := &gateProofTrace{}
	identities, ok := st.(mergeIdentityStore)
	if !ok {
		t.Fatalf("fixture store is %T", st)
	}
	d.Store = gateProofLockStore{identities, trace}
	d.ViewPullRequest = func(ctx context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		pr, err := forge.view(ctx, repo, branch)
		trace.add(gateProofStep{Step: "read", Task: strings.TrimPrefix(branch, "conveyor/"), Head: pr.HeadSHA, Mergeable: pr.Mergeable, PR: pr.Number})
		return pr, err
	}
	d.RequestMerge = func(ctx context.Context, repo string, number int) error {
		trace.add(gateProofStep{Step: "merge", Task: task.ID, Head: githubtrigger.ExpectedHead(ctx), PR: number})
		return forge.merge(ctx, repo, number)
	}
	return ctx, st, task, d, forge, trace
}

// TestGateProofLockedRead: the merge act takes the task lock, reads the pull
// request under it, and only then asks GitHub to merge. A read that answers
// CONFLICTING asks for no merge, whatever an earlier read answered.
func TestGateProofLockedRead(t *testing.T) {
	t.Run("lock then read then merge", func(t *testing.T) {
		ctx, st, task, d, forge, trace := gateProofLockedFixture(t, "gate-proof-lock-order")
		// A transport failure keeps the request unconfirmed, so the act makes
		// no second read to confirm the merge.
		forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		got := trace.all()
		if len(got) == 0 || got[0].Step != "lock" {
			t.Fatalf("want lock before PR read, got %+v", got)
		}
		want := []gateProofStep{
			{Step: "lock", Task: task.ID},
			{Step: "read", Task: task.ID, PR: 7, Head: gateHead, Mergeable: "MERGEABLE"},
			{Step: "merge", Task: task.ID, PR: 7, Head: gateHead},
			{Step: "unlock", Task: task.ID},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("want lock/read/merge/unlock %+v, got %+v", want, got)
		}
		if requested := gateProofCount(t, st, ctx, task.ID, "merge.requested"); requested != 1 || forge.merges != 1 {
			t.Fatalf("merge.requested events=%d merge calls=%d, want 1 of each", requested, forge.merges)
		}
		if !errors.Is(err, ErrGateMergeUnconfirmed) {
			t.Fatalf("err=%v, want %v", err, ErrGateMergeUnconfirmed)
		}
	})
	t.Run("conflict on the locked read", func(t *testing.T) {
		ctx, st, task, d, forge, trace := gateProofLockedFixture(t, "gate-proof-lock-conflict")
		if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State != "MERGEABLE" {
			t.Fatalf("readiness=%+v err=%v, want MERGEABLE before the act", readiness, err)
		}
		earlier := len(trace.all())
		forge.mu.Lock()
		forge.pr.Mergeable = "CONFLICTING"
		forge.mu.Unlock()
		_, err := d.MergeAtGate(ctx, task, gateOperator)
		got := trace.all()[earlier:]
		for _, step := range got {
			if step.Step == "merge" {
				t.Fatalf("conflicting reread reached merge: got %+v, want no merge step", got)
			}
		}
		want := []gateProofStep{
			{Step: "lock", Task: task.ID},
			{Step: "read", Task: task.ID, PR: 7, Head: gateHead, Mergeable: "CONFLICTING"},
			{Step: "unlock", Task: task.ID},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("want lock/read CONFLICTING/unlock %+v, got %+v", want, got)
		}
		var notReady *ErrGateMergeNotReady
		if !errors.As(err, &notReady) || notReady.State != "CONFLICTING" {
			t.Fatalf("err=%v, want readiness CONFLICTING", err)
		}
		if requested := gateProofCount(t, st, ctx, task.ID, "merge.requested"); requested != 0 || forge.merges != 0 {
			t.Fatalf("merge.requested events=%d merge calls=%d, want 0 of each", requested, forge.merges)
		}
		assertGatePending(t, st, ctx, task.ID)
	})
}

// gateProofIdentityStore answers each person's own identity.
type gateProofIdentityStore struct {
	mergeIdentityStore
	people map[string]core.CallerIdentity
}

func (s gateProofIdentityStore) GetCallerIdentity(_ context.Context, userID, _ string) (core.CallerIdentity, error) {
	person, ok := s.people[userID]
	if !ok {
		return core.CallerIdentity{}, fmt.Errorf("person %s: %w", userID, store.ErrNotFound)
	}
	return person, nil
}

// The people of these tests. The author holds no gate capability, so the
// author is untrusted and another person's approval counts.
const (
	gateProofAuthor   = "no-gates-proof-author"
	gateProofAssignee = "usr-proof-assignee"
	gateProofFirst    = "usr-proof-first"
	gateProofSecond   = "usr-proof-second"
	gateProofReviewer = "usr-proof-reviewer"
)

func gateProofPeople() map[string]core.CallerIdentity {
	return map[string]core.CallerIdentity{
		gateProofAuthor:   {ID: gateProofAuthor, DisplayName: "Ada Author", Email: "ada.author@example.com"},
		gateProofAssignee: {ID: gateProofAssignee, DisplayName: "Asa Assignee", Email: "asa.assignee@example.com"},
		gateProofFirst:    {ID: gateProofFirst, DisplayName: "Fay First", Email: "fay.first@example.com"},
		gateProofSecond:   {ID: gateProofSecond, DisplayName: "Sol Second", Email: "sol.second@example.com"},
		gateProofReviewer: {ID: gateProofReviewer, DisplayName: "Ren Reviewer", Email: "ren.reviewer@example.com"},
	}
}

func gateProofActor(userID string) core.Actor {
	return core.Actor{ID: store.UserActorID(userID), Role: core.ActorUser}
}

// gateProofRiskFixture is riskGateFixture for a gate-on enforcing task that
// the author created, assigned to another member, whose people each have
// their own identity.
func gateProofRiskFixture(t *testing.T, id string, tier riskpolicy.Tier) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge) {
	t.Helper()
	ctx := store.WithActor(forgeReconcileCtx(), gateProofActor(gateProofAuthor))
	st := gateProofIdentityStore{mergeIdentityStore{store.NewMemory()}, gateProofPeople()}
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, NextStage: core.StageReview,
		ReviewedHeadSHA: gateHead, MergeApproval: true, PolicyVersion: 1, CreatedAt: time.Now().UTC(), Assignee: &core.TaskAssignee{UserID: gateProofAssignee},
		SetupContract: config.PolicyContract{Risk: riskPolicyFor(riskpolicy.ModeEnforce)}}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	recordPathRating(t, st, ctx, id, riskMergeCase{riskpolicy.ModeEnforce, tier, 0})
	out, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil || out.Task.State != core.TaskAwaiting || out.Task.GateKind != core.GateKindMergeApproval || !out.Task.MergeApproval || out.Task.ReviewedHeadSHA != gateHead {
		t.Fatalf("gate task=%+v err=%v", out.Task, err)
	}
	openPullRequest(t, st, ctx, id, 7, gateHead)
	createReviewRound(t, st, ctx, id, 1)
	d := newForgeDispatcher(st)
	forge := &gateForge{pr: githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: gateHead, HeadRef: task.Branch, URL: "https://github.test/acme/app/pull/7"}}
	d.ViewPullRequest, d.RequestMerge = forge.view, forge.merge
	if err := d.SyncReviewPolicyStatus(ctx, id); err != nil {
		t.Fatal(err)
	}
	return ctx, st, out.Task, d, forge
}

// gateProofApprovedFixture is gateProofRiskFixture at the low tier after the
// reviewer approved the head. The gate requires one person, so that approval
// meets every requirement before anyone asks for the merge.
func gateProofApprovedFixture(t *testing.T, id string) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge) {
	t.Helper()
	ctx, st, task, d, forge := gateProofRiskFixture(t, id, riskpolicy.TierLow)
	reviewer := gateProofActor(gateProofReviewer)
	if _, err := d.RecordApproval(store.WithActor(ctx, reviewer), task, reviewer, gateHead); err != nil {
		t.Fatal(err)
	}
	evaluation, err := d.EvaluateApprovals(ctx, task, "")
	if err != nil || !evaluation.Enforced || evaluation.Head != gateHead || evaluation.ReviewRound != 1 || evaluation.Status.Required != 1 || evaluation.Status.Recorded != 1 || !evaluation.Status.Satisfied {
		t.Fatalf("evaluation=%+v err=%v, want requirements already met by one approval", evaluation, err)
	}
	return ctx, st, task, d, forge
}

// TestGateProofActingTrailer: the commit message that reaches GitHub names the
// person who performed the merge act, not the author, the assignee, or the
// earlier approver, and the App's installation token sends it.
func TestGateProofActingTrailer(t *testing.T) {
	const installationToken, personalToken = "proof-installation-token", "proof-synthetic-personal-token"
	ctx, st, task, d, forge := gateProofRiskFixture(t, "gate-proof-trailer", riskpolicy.TierHigh)
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{
		ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, ClaimantID: core.TaskRunClaimantID(gateProofAuthor)})}); err != nil {
		t.Fatal(err)
	}

	type sentRequest struct{ method, url, authorization, body string }
	var sent []sentRequest
	client := githubtrigger.NewAppClient(&http.Client{Transport: appTestTransport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		sent = append(sent, sentRequest{r.Method, r.URL.String(), r.Header.Get("Authorization"), string(body)})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"merged":true}`)), Request: r}, nil
	})}, "https://github.invalid")
	run := client.Runner(installationToken, githubtrigger.AppIdentity("test"))
	d.RequestMerge = func(ctx context.Context, repo string, number int) error {
		if _, err := run(ctx, "pr", "merge", strconv.Itoa(number), "--repo", repo, "--merge", "--match-head-commit", githubtrigger.ExpectedHead(ctx)); err != nil {
			return err
		}
		return forge.merge(ctx, repo, number)
	}
	// In this fake only the App path above may send the merge, so a direct
	// call of the credential path is a bypass.
	var bypassed []string
	d.RequestMergeWithCredential = func(_ context.Context, _ string, _ int, token string) error {
		bypassed = append(bypassed, token)
		return errors.New("credential path is not the App path")
	}

	// The earlier approver's act records an approval and sends nothing.
	first, second := gateProofActor(gateProofFirst), gateProofActor(gateProofSecond)
	var pending *RiskApprovalPending
	if _, err := d.MergeAtGate(store.WithActor(ctx, first), task, first); !errors.As(err, &pending) || !pending.Recorded || pending.Evaluation.Status.Remaining != 1 {
		t.Fatalf("earlier approval err=%v pending=%+v, want one recorded with one remaining", err, pending)
	}
	before := gateProofRead(t, st, ctx, task.ID)
	authors, unknown := store.TaskAuthors(before.Events, before.Orders)
	if unknown || !reflect.DeepEqual(authors, []string{gateProofAuthor}) {
		t.Fatalf("authors=%v unknown=%t, want %s", authors, unknown, gateProofAuthor)
	}
	if created := before.Events[0]; created.Kind != "task.created" || created.ActorID != store.UserActorID(gateProofAuthor) {
		t.Fatalf("first event=%+v, want task.created by %s", created, gateProofAuthor)
	}
	if before.Task.Assignee == nil || before.Task.Assignee.UserID != gateProofAssignee {
		t.Fatalf("assignee=%+v, want %s", before.Task.Assignee, gateProofAssignee)
	}
	if len(before.Approvals) != 1 || before.Approvals[0].UserID != gateProofFirst || before.Approvals[0].HeadSHA != gateHead {
		t.Fatalf("approvals=%s, want one by %s at %s", before.ApprovalsText, gateProofFirst, gateHead)
	}
	evaluation, err := d.EvaluateApprovals(ctx, before.Task, gateProofSecond)
	if err != nil || !evaluation.Status.ProspectiveEligible || evaluation.Status.Recorded != 2 || !evaluation.Status.Satisfied {
		t.Fatalf("evaluation=%+v err=%v, want %s to complete two approvals", evaluation.Status, err, gateProofSecond)
	}
	if len(sent) != 0 || forge.merges != 0 {
		t.Fatalf("requests before the last act=%+v merges=%d, want none", sent, forge.merges)
	}

	out, err := d.MergeAtGate(store.WithActor(ctx, second), task, second)
	if len(bypassed) != 0 {
		t.Fatalf("personal credential path called: got %d calls, want 0", len(bypassed))
	}
	if len(sent) != 1 || sent[0].method != http.MethodPut || sent[0].url != "https://github.invalid/repos/acme/app/pulls/7/merge" {
		t.Fatalf("requests=%+v err=%v, want one PUT of pull request 7's merge", sent, err)
	}
	if sent[0].authorization != "Bearer "+installationToken {
		t.Fatalf("authorization=%q, want the installation token", sent[0].authorization)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(sent[0].body), &body); err != nil {
		t.Fatal(err)
	}
	if body["sha"] != gateHead {
		t.Fatalf("merge sha=%v, want %s", body["sha"], gateHead)
	}
	if want := "Approved-by: Sol Second <sol.second@example.com>"; body["commit_message"] != want {
		t.Fatalf("Approved-by names wrong operator: got %q, want %q", body["commit_message"], want)
	}
	if err != nil || out.State != core.TaskMerged || forge.merges != 1 {
		t.Fatalf("out=%+v err=%v merges=%d, want a confirmed merge", out, err, forge.merges)
	}
	after := gateProofRead(t, st, ctx, task.ID)
	for _, kind := range []string{"merge.requested", "merge.confirmed"} {
		payloads := after.payloads(t, kind)
		if len(payloads) != 1 || payloads[0]["approving_operator_user_id"] != gateProofSecond || payloads[0]["approving_operator_display_name"] != "Sol Second" {
			t.Fatalf("%s=%v, want one naming %s", kind, payloads, gateProofSecond)
		}
	}
	for _, event := range after.Events {
		if strings.Contains(string(event.Payload), installationToken) {
			t.Fatalf("%s stores the installation token", event.Kind)
		}
	}

	// The trap above does see a direct call.
	if err := d.RequestMergeWithCredential(ctx, "acme/app", 7, personalToken); err == nil || !reflect.DeepEqual(bypassed, []string{personalToken}) {
		t.Fatalf("bypass trap recorded %d calls err=%v, want the one direct call", len(bypassed), err)
	}
}

// gateProofCredit is whom a task's recorded merge credits.
type gateProofCredit struct {
	Interventions, Approvals, Bound, Confirmed, Reconciled []string
}

func gateProofReadCredit(t *testing.T, st store.Store, ctx context.Context, id string) gateProofCredit {
	t.Helper()
	record := gateProofRead(t, st, ctx, id)
	var credit gateProofCredit
	for _, item := range record.Interventions {
		credit.Interventions = append(credit.Interventions, fmt.Sprintf("%s %s by %s", item.Action, item.ReasonCode, item.ActorID))
	}
	for _, approval := range record.Approvals {
		credit.Approvals = append(credit.Approvals, fmt.Sprintf("%s %s round %d by %s", approval.Kind, approval.HeadSHA, approval.ReviewRound, approval.UserID))
	}
	for _, payload := range record.payloads(t, "approval.bound") {
		credit.Bound = append(credit.Bound, fmt.Sprint(payload["approved_head"]))
	}
	for _, payload := range record.payloads(t, "merge.confirmed") {
		credit.Confirmed = append(credit.Confirmed, fmt.Sprintf("%v for %v merged by %v", payload["head_sha"], payload["approving_operator_user_id"], payload["merged_by"]))
	}
	for _, payload := range record.payloads(t, "merge.reconciled") {
		credit.Reconciled = append(credit.Reconciled, fmt.Sprintf("%v merged by %v", payload["head_sha"], payload["merged_by"]))
	}
	return credit
}

func gateProofApprovalOf(userID string) string {
	return string(core.TaskApprovalPerson) + " " + gateHead + " round 1 by " + userID
}

// gateProofNoCredit is a task that holds only the reviewer's approval from
// before any merge request, with the given reconciled merges.
func gateProofNoCredit(reconciled ...string) gateProofCredit {
	return gateProofCredit{Approvals: []string{gateProofApprovalOf(gateProofReviewer)}, Reconciled: reconciled}
}

// gateProofCreditOf is the credit of one person's confirmed merge.
func gateProofCreditOf(userID, mergedBy string) gateProofCredit {
	return gateProofCredit{
		Interventions: []string{"approve merge-at-gate by " + store.UserActorID(userID)},
		Approvals:     []string{gateProofApprovalOf(gateProofReviewer), gateProofApprovalOf(userID)},
		Bound:         []string{gateHead},
		Confirmed:     []string{gateHead + " for " + userID + " merged by " + mergedBy},
	}
}

// gateProofControlMerge lets one person merge a fresh gate, so the readers
// that find no credit for that person elsewhere are seen to find it here.
func gateProofControlMerge(t *testing.T, id, userID string) {
	t.Helper()
	ctx, st, task, d, _ := gateProofApprovedFixture(t, id)
	actor := gateProofActor(userID)
	if out, err := d.MergeAtGate(store.WithActor(ctx, actor), task, actor); err != nil || out.State != core.TaskMerged {
		t.Fatalf("control merge by %s out=%+v err=%v", userID, out, err)
	}
	if got, want := gateProofReadCredit(t, st, ctx, task.ID), gateProofCreditOf(userID, "conveyor-app"); !reflect.DeepEqual(got, want) {
		t.Fatalf("control credit=%+v, want %+v", got, want)
	}
}

// gateProofTwoRequests has the first person's merge request end in a
// connection reset, then the second person's in answer, at one gate. It checks
// what is stored before GitHub merges anything.
func gateProofTwoRequests(t *testing.T, id string, answer, wantErr error, wantReason string) (context.Context, store.Store, core.Task, *Dispatcher, *gateForge) {
	t.Helper()
	ctx, st, task, d, forge := gateProofApprovedFixture(t, id)
	for _, act := range []struct {
		userID  string
		answer  error
		wantErr error
	}{
		{gateProofFirst, errors.New("connection reset"), ErrGateMergeUnconfirmed},
		{gateProofSecond, answer, wantErr},
	} {
		prospective, err := d.EvaluateApprovals(ctx, task, act.userID)
		if err != nil || !prospective.Status.ProspectiveEligible {
			t.Fatalf("%s evaluation=%+v err=%v, want an eligible person", act.userID, prospective.Status, err)
		}
		forge.answer = func(*githubtrigger.PullRequest) error { return act.answer }
		actor := gateProofActor(act.userID)
		if _, err := d.MergeAtGate(store.WithActor(ctx, actor), task, actor); !errors.Is(err, act.wantErr) {
			t.Fatalf("%s merge err=%v, want %v", act.userID, err, act.wantErr)
		}
	}
	record := gateProofRead(t, st, ctx, task.ID)
	var reasons []string
	for _, failed := range record.payloads(t, "merge.failed") {
		reasons = append(reasons, fmt.Sprintf("%v by %v", failed["reason_code"], failed["approving_operator_user_id"]))
	}
	if want := []string{"merge_unconfirmed by " + gateProofFirst, wantReason + " by " + gateProofSecond}; !reflect.DeepEqual(reasons, want) {
		t.Fatalf("merge.failed=%v, want %v", reasons, want)
	}
	// The gate opened once, and both requests follow it.
	var episode []string
	for _, event := range record.Events {
		var payload map[string]any
		if event.Kind != "task.state_changed" && event.Kind != "merge.requested" {
			continue
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if event.Kind == "task.state_changed" {
			if payload["command"] == string(core.TaskGateMerge) {
				episode = append(episode, "gate")
			}
			continue
		}
		episode = append(episode, fmt.Sprintf("%v %v at %v %v", payload["approving_operator_user_id"], payload["approving_operator_display_name"], payload["gate_kind"], payload["head_sha"]))
	}
	if want := []string{"gate", gateProofFirst + " Fay First at merge_approval " + gateHead, gateProofSecond + " Sol Second at merge_approval " + gateHead}; !reflect.DeepEqual(episode, want) {
		t.Fatalf("gate episode=%v, want %v", episode, want)
	}
	if forge.merges != 2 {
		t.Fatalf("merge calls=%d, want 2", forge.merges)
	}
	assertGatePending(t, st, ctx, task.ID)
	if credit := gateProofReadCredit(t, st, ctx, task.ID); !reflect.DeepEqual(credit, gateProofNoCredit()) {
		t.Fatalf("credit before GitHub merged=%+v, want %+v", credit, gateProofNoCredit())
	}
	return ctx, st, task, d, forge
}

// TestGateProofLatestPending: two people request the merge at one gate and
// neither request is refused. A later GitHub merge credits only the second
// person (DEC-271; DEC-272).
func TestGateProofLatestPending(t *testing.T) {
	ctx, st, task, d, forge := gateProofTwoRequests(t, "gate-proof-latest-pending", errors.New("connection reset"), ErrGateMergeUnconfirmed, "merge_unconfirmed")
	observeOutside(t, ctx, d, forge, task.ID)
	if got, want := gateProofReadCredit(t, st, ctx, task.ID), gateProofCreditOf(gateProofSecond, "github-operator"); !reflect.DeepEqual(got, want) {
		t.Fatalf("latest credit: want B only %+v, got %+v", want, got)
	}
	assertGateMergedBy(t, st, ctx, task.ID, gateProofSecond)

	gateProofControlMerge(t, "gate-proof-latest-pending-control", gateProofFirst)
	// The credited merge reconciled nothing; a merge that nobody requested
	// does, and the same reader shows it.
	ctx, st, task, d, forge = gateProofApprovedFixture(t, "gate-proof-latest-pending-outside")
	observeOutside(t, ctx, d, forge, task.ID)
	if got, want := gateProofReadCredit(t, st, ctx, task.ID), gateProofNoCredit(gateHead+" merged by github-operator"); !reflect.DeepEqual(got, want) {
		t.Fatalf("control credit=%+v, want %+v", got, want)
	}
}

// TestGateProofLatestRefused: GitHub refuses the second person's request, so
// no request is pending. A later GitHub merge credits neither person and
// records the GitHub actor (DEC-272).
func TestGateProofLatestRefused(t *testing.T) {
	ctx, st, task, d, forge := gateProofTwoRequests(t, "gate-proof-latest-refused",
		githubtrigger.StatusError(http.StatusConflict, errors.New("409 head moved")), ErrGateMergeRefused, "forge_merge_failed")
	observeOutside(t, ctx, d, forge, task.ID)
	if command := lastStateCommand(t, st, ctx, task.ID); command != core.TaskMergeRecover {
		t.Fatalf("refused request: want merge.recover, got %s with credit %+v", command, gateProofReadCredit(t, st, ctx, task.ID))
	}
	if reconciled := reconciledPayload(t, st, ctx, task.ID); reconciled["merged_by"] != "github-operator" || reconciled["head_sha"] != gateHead {
		t.Fatalf("merge.reconciled: want github-operator at %s, got %v at %v", gateHead, reconciled["merged_by"], reconciled["head_sha"])
	}
	assertRecoveredOutside(t, st, ctx, task.ID)
	if got, want := gateProofReadCredit(t, st, ctx, task.ID), gateProofNoCredit(gateHead+" merged by github-operator"); !reflect.DeepEqual(got, want) {
		t.Fatalf("refused credit=%+v, want %+v", got, want)
	}

	gateProofControlMerge(t, "gate-proof-latest-refused-first", gateProofFirst)
	gateProofControlMerge(t, "gate-proof-latest-refused-second", gateProofSecond)
}

// A task decision that cannot take effect stops the merge before the forge is
// asked, and a person's adoption clears the stop.
func TestMergeAtGateWaitsForTaskDecision(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-decision")
	// Only a live claim records a task decision, and the fixture task is past
	// its claims, so the store answers the reads with one.
	decision := core.Decision{ID: "DEC-1", Status: core.DecisionProposed, AuthorKind: core.DecisionFactory, OwnerKind: core.DecisionFactory, OriginTaskID: task.ID, Kind: core.DecisionStandard}
	d.Store = decisionListStore{mergeIdentityStore: st.(mergeIdentityStore), decisions: []core.Decision{decision}, reviewed: []string{decision.ID}}
	_, err := d.MergeAtGate(ctx, task, gateOperator)
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != MergeDecisionPendingCode || !MergeRouteRefusal(err) || !errors.Is(err, store.ErrDecisionAuthority) || forge.merges != 0 {
		t.Fatalf("error=%v merges=%d", err, forge.merges)
	}
	assertGatePending(t, st, ctx, task.ID)
	decision.OwnerKind = core.DecisionHuman
	d.Store = decisionListStore{mergeIdentityStore: st.(mergeIdentityStore), decisions: []core.Decision{decision}, reviewed: []string{decision.ID}}
	if out, err := d.MergeAtGate(ctx, task, gateOperator); err != nil || out.State != core.TaskMerged || forge.merges != 1 {
		t.Fatalf("out=%+v err=%v merges=%d", out, err, forge.merges)
	}
}

type decisionListStore struct {
	mergeIdentityStore
	decisions []core.Decision
	reviewed  []string
	// modes and repository are what the store would read for the task.
	modes      core.DecisionModes
	repository string
}

func (s decisionListStore) ListTaskPendingDecisions(context.Context, string) ([]core.Decision, error) {
	return s.decisions, nil
}

func (s decisionListStore) GetTaskDecisionState(context.Context, string) (store.TaskDecisionState, error) {
	return store.TaskDecisionState{Pending: s.decisions, Reviewed: s.reviewed, Modes: s.modes, Repository: s.repository}, nil
}

// The merge judges the stated effects again. Text that describes an effect after
// "None", or that Conveyor does not know, sends nothing to the forge.
func TestMergeAtGateChecksStatedEffects(t *testing.T) {
	accepted := map[string]string{"Requirements": "No confirmed requirement changes for req-reader.", "Cost": "No money is spent for req-reader.",
		"Data access": "Nobody gains or loses access to data for req-reader.", "Irreversible acts": "A later commit restores the present state without loss for req-reader."}
	for name, test := range map[string]struct {
		label, line string
		merges      int
	}{
		"accepted":   {"Cost", accepted["Cost"], 1},
		"spending":   {"Cost", "The reader costs 500 USD annually.", 0},
		"access":     {"Data access", "Guests can now read every file.", 0},
		"unfamiliar": {"Cost", "The reader stays as it is today.", 0},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, st, task, d, forge := gateMergeFixture(t, "gate-effects-"+name)
			context := "## Effects\n"
			for label, line := range accepted {
				if label == test.label {
					line = test.line
				}
				context += "\n- " + label + ": None. " + line
			}
			decision := core.Decision{ID: "DEC-1", Status: core.DecisionProposed, AuthorKind: core.DecisionFactory, OwnerKind: core.DecisionFactory, OriginTaskID: task.ID, Kind: core.DecisionStandard,
				Summary: "One reader parses every file.", Statement: "Use one reader.", Context: context, RequirementIDs: []string{"req-reader"}}
			d.Store = decisionListStore{mergeIdentityStore: st.(mergeIdentityStore), decisions: []core.Decision{decision}, reviewed: []string{decision.ID},
				modes: core.DecisionModes{Task: core.DecisionModeProductOnly}, repository: task.Repo}
			_, err := d.MergeAtGate(ctx, task, gateOperator)
			if forge.merges != test.merges || (test.merges == 0) != errors.Is(err, store.ErrDecisionAuthority) || (test.merges == 1 && err != nil) {
				t.Fatalf("error=%v merges=%d", err, forge.merges)
			}
			if test.merges == 0 {
				assertGatePending(t, st, ctx, task.ID)
			}
		})
	}
}

// A blocked merge names every decision at once, with the act that clears each.
func TestMergeRefusalNamesEachTaskDecision(t *testing.T) {
	ctx, st, task, d, forge := gateMergeFixture(t, "gate-decisions")
	decision := func(id string, owner core.DecisionParty) core.Decision {
		return core.Decision{ID: id, Status: core.DecisionProposed, AuthorKind: core.DecisionFactory, OwnerKind: owner, OriginTaskID: task.ID, Kind: core.DecisionStandard}
	}
	d.Store = decisionListStore{mergeIdentityStore: st.(mergeIdentityStore), reviewed: []string{"DEC-1"},
		decisions: []core.Decision{decision("DEC-1", core.DecisionFactory), decision("DEC-2", core.DecisionHuman)}}
	_, err := d.MergeAtGate(ctx, task, gateOperator)
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.NextStep == nil || !errors.Is(err, store.ErrDecisionReview) || forge.merges != 0 {
		t.Fatalf("error=%v merges=%d", err, forge.merges)
	}
	for _, want := range []string{"Adopt DEC-1 to keep the choice, or dismiss it.", "Dismiss DEC-2. Adoption does not clear this refusal."} {
		if !strings.Contains(refusal.NextStep.Text, want) {
			t.Errorf("step %q lacks %q", refusal.NextStep.Text, want)
		}
	}
	if !strings.Contains(refusal.Message, "DEC-1, DEC-2") {
		t.Errorf("message %q does not name both decisions", refusal.Message)
	}
	assertGatePending(t, st, ctx, task.ID)
}
