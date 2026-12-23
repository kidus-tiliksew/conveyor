package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

func forgeReconcileCtx() context.Context {
	return store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "test")
}

func forbidMergeCalls(t *testing.T, d *Dispatcher) {
	t.Helper()
	d.RequestMerge = func(context.Context, string, int) error {
		t.Fatal("RequestMerge called")
		return nil
	}
	d.RequestMergeWithCredential = func(context.Context, string, int, string) error {
		t.Fatal("RequestMergeWithCredential called")
		return nil
	}
}

func completeVerificationAtHead(t *testing.T, st store.Store, ctx context.Context, taskID, head string) {
	t.Helper()
	jobID := taskID + "-verify"
	if err := st.CreateJob(ctx, core.Job{ID: jobID, TaskID: taskID, Stage: core.StageVerify, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: jobID, JobID: jobID, TaskID: taskID, Stage: core.StageVerify, HeadSHA: head, CreatedAt: time.Now().UTC()}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "verify-session", ClientToken: "verify-token", Lease: time.Minute, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	claimed.State = core.WorkOrderCompleted
	claimed.HeadSHA = head
	claimed.VerificationContextID = "sealed-context"
	if err := storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitVerification); err != nil {
		t.Fatal(err)
	}
}

func openPullRequest(t *testing.T, st store.Store, ctx context.Context, taskID string, number int, head string) {
	t.Helper()
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{
		"repository": "acme/app", "number": number, "head_sha": head,
	})}); err != nil {
		t.Fatal(err)
	}
}

func mergedPull(task core.Task, number int, head, commit, mergedBy string) githubtrigger.PullRequest {
	return githubtrigger.PullRequest{
		Number: number, URL: fmt.Sprintf("https://github.com/acme/app/pull/%d", number),
		State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: head, HeadRef: task.Branch,
		MergeCommitSHA: commit, MergedBy: mergedBy, BaseSHA: "base",
	}
}

func newForgeDispatcher(st store.Store) *Dispatcher {
	d := New(st, &config.Config{Workspace: "test", Repos: []config.Repo{{Name: "app", GitHub: "acme/app"}}}, nil)
	// GitHub accepts every conveyor/review-policy write unless a test
	// replaces the publisher.
	d.PublishPolicyStatus = func(context.Context, githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
		return githubtrigger.PolicyStatusResult{Written: true}, nil
	}
	return d
}

func enterMergeGate(t *testing.T, st store.Store, ctx context.Context, id, reviewed, approved string, mergeApproval bool) core.Task {
	t.Helper()
	task := core.Task{
		ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id,
		State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: reviewed, ApprovedHeadSHA: approved,
		MergeApproval: mergeApproval, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	out, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil {
		t.Fatal(err)
	}
	if out.Task.State != core.TaskAwaiting || out.Task.GateKind != core.GateKindMergeApproval || out.Task.ReviewedHeadSHA != reviewed {
		t.Fatalf("gate task=%+v", out.Task)
	}
	return out.Task
}

func reconciledPayload(t *testing.T, st store.Store, ctx context.Context, taskID string) map[string]any {
	t.Helper()
	events, err := st.ListEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	count := 0
	for _, event := range events {
		if event.Kind != "merge.reconciled" {
			continue
		}
		count++
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatalf("merge.reconciled events=%d", count)
	}
	return payload
}

// A merged task accepts its own recorded merge.confirmed after the approval
// moved; a different merge commit or pull request does not match
// (component-submission-merge "Observed merges"; AC-3.5).
func TestObservedMergeOfMergedTaskAcceptsRecordedMergeConfirmed(t *testing.T) {
	ctx, st := forgeReconcileCtx(), store.NewMemory()
	task := core.Task{ID: "merged", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/merged", State: core.TaskMerged, ApprovedHeadSHA: "later", ReviewedHeadSHA: "later", CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, task.ID, 12, "opened-head")
	// Only the first merge.confirmed names this repository, pull request, and
	// head; the others differ in exactly one identity field.
	for _, confirmed := range []map[string]any{
		{"repository": "acme/app", "pull_request": 12, "head_sha": "merged-head", "merge_commit_sha": "landed"},
		{"repository": "acme/other", "pull_request": 12, "head_sha": "opened-head", "merge_commit_sha": "landed"},
		{"repository": "acme/app", "pull_request": 13, "head_sha": "opened-head", "merge_commit_sha": "landed"},
	} {
		if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(confirmed)}); err != nil {
			t.Fatal(err)
		}
	}
	seeded, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	before := len(seeded)
	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	cases := []struct {
		name string
		pr   githubtrigger.PullRequest
		want bool
	}{
		{"recorded merge", mergedPull(task, 12, "merged-head", "landed", "conveyor"), true},
		{"other merge commit", mergedPull(task, 12, "merged-head", "other", "conveyor"), false},
		{"opened head without its merge.confirmed", mergedPull(task, 12, "opened-head", "landed", "conveyor"), false},
	}
	for _, tc := range cases {
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, tc.pr)
		if err != nil || accepted != tc.want {
			t.Fatalf("%s: accepted=%t err=%v, want %t", tc.name, accepted, err, tc.want)
		}
	}
	if events, err := st.ListEvents(ctx, task.ID); err != nil || len(events) != before {
		t.Fatalf("merged-task reconcile wrote events %d -> %d err=%v", before, len(events), err)
	}
}

func assertNoApprovalBound(t *testing.T, st store.Store, ctx context.Context, taskID string) {
	t.Helper()
	if count, _ := st.CountEvents(ctx, taskID, "approval.bound"); count != 0 {
		t.Fatalf("approval.bound events=%d", count)
	}
	current, err := st.GetTask(ctx, taskID)
	if err != nil || current.ApprovedHeadSHA != "" {
		t.Fatalf("approved head=%q err=%v", current.ApprovedHeadSHA, err)
	}
}

func assertStillAtMergeGate(t *testing.T, st store.Store, ctx context.Context, taskID string) {
	t.Helper()
	current, err := st.GetTask(ctx, taskID)
	if err != nil || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	for _, kind := range []string{"merge.reconciled", "merge.failed"} {
		if count, _ := st.CountEvents(ctx, taskID, kind); count != 0 {
			t.Fatalf("%s events=%d", kind, count)
		}
	}
}

func TestObservedMergeAtMergeGateReconcilesToMerged(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := enterMergeGate(t, st, ctx, "gate-merged", "reviewed-head", "", true)
	openPullRequest(t, st, ctx, task.ID, 12, "reviewed-head")
	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	pr := mergedPull(task, 12, "reviewed-head", "landed", "github-operator")
	accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, pr)
	if err != nil || !accepted {
		t.Fatalf("accepted=%t err=%v", accepted, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || current.GateKind != "" {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	payload := reconciledPayload(t, st, ctx, task.ID)
	if payload["result"] != "merged_outside_conveyor" || payload["merged_by"] != "github-operator" {
		t.Fatalf("payload=%v", payload)
	}
	repeat, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, pr)
	if err != nil || !repeat {
		t.Fatalf("repeat accepted=%t err=%v", repeat, err)
	}
	if count, _ := st.CountEvents(ctx, task.ID, "merge.reconciled"); count != 1 {
		t.Fatalf("repeat events=%d", count)
	}
	assertNoApprovalBound(t, st, ctx, task.ID)

	t.Run("merged without a merge commit waits at the gate", func(t *testing.T) {
		pending := enterMergeGate(t, st, ctx, "gate-no-commit", "pending-head", "", true)
		openPullRequest(t, st, ctx, pending.ID, 15, "pending-head")
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", pending.ID, mergedPull(pending, 15, "pending-head", "", "github-operator"))
		if err != nil || accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		assertStillAtMergeGate(t, st, ctx, pending.ID)
	})

	t.Run("old approval does not hide the reviewed head", func(t *testing.T) {
		variant := enterMergeGate(t, st, ctx, "gate-new-head", "new-reviewed", "old-approved", true)
		openPullRequest(t, st, ctx, variant.ID, 13, "new-reviewed")
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", variant.ID, mergedPull(variant, 13, "new-reviewed", "landed-new", "github-operator"))
		if err != nil || !accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		current, err := st.GetTask(ctx, variant.ID)
		if err != nil || current.State != core.TaskMerged {
			t.Fatalf("task=%+v err=%v", current, err)
		}
	})

	t.Run("verify stage does not block an observed merge", func(t *testing.T) {
		verified := core.Task{
			ID: "gate-verified", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/gate-verified",
			State: core.TaskRunning, NextStage: core.StageVerify, ReviewedHeadSHA: "verified-head", MergeApproval: true,
			SetupContract: config.PolicyContract{VerifyStage: true}, CreatedAt: time.Now().UTC(),
		}
		if err := st.CreateTask(ctx, verified); err != nil {
			t.Fatal(err)
		}
		out, err := taskops.New(st).Perform(ctx, verified.ID, taskops.Command{Kind: core.TaskGateMerge})
		if err != nil {
			t.Fatal(err)
		}
		completeVerificationAtHead(t, st, ctx, verified.ID, "verified-head")
		openPullRequest(t, st, ctx, verified.ID, 14, "verified-head")
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", verified.ID, mergedPull(out.Task, 14, "verified-head", "landed-verified", "github-operator"))
		if err != nil || !accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
	})
}

// enterEventHeadMergeGate parks a merge gate whose reviewed head is recorded
// only on the review event, leaving ReviewedHeadSHA empty.
func enterEventHeadMergeGate(t *testing.T, st store.Store, ctx context.Context, id string, number int) core.Task {
	t.Helper()
	task := enterMergeGate(t, st, ctx, id, "", "", true)
	if err := st.AppendEvent(ctx, core.Event{TaskID: id, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"verdict": "approve", "reviewed_commit_sha": "event-head"})}); err != nil {
		t.Fatal(err)
	}
	openPullRequest(t, st, ctx, id, number, "event-head")
	return task
}

func TestObservedMergeAtEventOnlyReviewedHead(t *testing.T) {
	t.Run("repeat observation stays reconciled", func(t *testing.T) {
		ctx := forgeReconcileCtx()
		st := store.NewMemory()
		task := enterEventHeadMergeGate(t, st, ctx, "event-head-repeat", 31)
		d := newForgeDispatcher(st)
		forbidMergeCalls(t, d)
		pr := mergedPull(task, 31, "event-head", "landed", "github-operator")
		for attempt := range 2 {
			accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, pr)
			if err != nil || !accepted {
				t.Fatalf("attempt %d accepted=%t err=%v", attempt, accepted, err)
			}
		}
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != core.TaskMerged || current.ReviewedHeadSHA != "" {
			t.Fatalf("task=%+v err=%v", current, err)
		}
		reconciledPayload(t, st, ctx, task.ID)
		assertNoApprovalBound(t, st, ctx, task.ID)
	})
	t.Run("readiness recovery then monitor observation", func(t *testing.T) {
		ctx := forgeReconcileCtx()
		st := store.NewMemory()
		task := enterEventHeadMergeGate(t, st, ctx, "event-head-tick", 32)
		d := newForgeDispatcher(st)
		forbidMergeCalls(t, d)
		pr := mergedPull(task, 32, "event-head", "landed", "github-operator")
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) { return pr, nil }
		if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 1 {
			t.Fatalf("reconciled=%d err=%v", reconciled, err)
		}
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, pr)
		if err != nil || !accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		reconciledPayload(t, st, ctx, task.ID)
		assertNoApprovalBound(t, st, ctx, task.ID)
	})
}

func TestObservedMergeAtOtherAwaitingGateIsIgnored(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	for _, kind := range []core.GateKind{core.GateKindJobFailure, core.GateKindPlanApproval, core.GateKind("")} {
		t.Run(string(kind), func(t *testing.T) {
			id := "other-" + string(kind)
			task := core.Task{
				ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id,
				State: core.TaskAwaiting, GateKind: kind, ReviewedHeadSHA: "reviewed-head", MergeApproval: true, CreatedAt: time.Now().UTC(),
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			openPullRequest(t, st, ctx, id, 21, "reviewed-head")
			accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", id, mergedPull(task, 21, "reviewed-head", "landed", "github-operator"))
			if err != nil || accepted {
				t.Fatalf("accepted=%t err=%v", accepted, err)
			}
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return mergedPull(task, 21, "reviewed-head", "landed", "github-operator"), nil
			}
			if readiness, err := d.ReadMergeReadiness(ctx, task); err != nil || readiness.State == "MERGED" {
				t.Fatalf("readiness=%+v err=%v", readiness, err)
			}
			if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 0 {
				t.Fatalf("sweep reconciled=%d err=%v", reconciled, err)
			}
			assertNoApprovalBound(t, st, ctx, id)
			current, err := st.GetTask(ctx, id)
			if err != nil || current.State != core.TaskAwaiting || current.GateKind != kind {
				t.Fatalf("task=%+v err=%v", current, err)
			}
			if count, _ := st.CountEvents(ctx, id, "merge.reconciled"); count != 0 {
				t.Fatalf("events=%d", count)
			}
			if count, _ := st.CountEvents(ctx, id, "merge.failed"); count != 0 {
				t.Fatalf("drift events=%d", count)
			}
		})
	}
}

func TestObservedMergeAtDifferentHeadRecordsDrift(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	d := newForgeDispatcher(st)
	forbidMergeCalls(t, d)
	assertDrift := func(t *testing.T, id, expected string, pr githubtrigger.PullRequest) {
		t.Helper()
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", id, pr)
		if err != nil || accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		repeat, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", id, pr)
		if err != nil || repeat {
			t.Fatalf("repeat accepted=%t err=%v", repeat, err)
		}
		events, err := st.ListEvents(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		failures := 0
		for _, event := range events {
			if event.Kind != "merge.failed" {
				continue
			}
			failures++
			var payload map[string]any
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload["reason_code"] != "merged_head_mismatch" || payload["merged_head_sha"] != pr.HeadSHA || payload["expected_head_sha"] != expected {
				t.Fatalf("payload=%v", payload)
			}
			if !strings.Contains(fmt.Sprint(payload["error"]), pr.HeadSHA) || !strings.Contains(fmt.Sprint(payload["error"]), expected) {
				t.Fatalf("error=%v", payload["error"])
			}
		}
		if failures != 1 {
			t.Fatalf("drift events=%d", failures)
		}
		if got := store.LatestForgeFailure(events); got == nil || got.Category != "merged_head_mismatch" {
			t.Fatalf("forge failure=%+v", got)
		}
	}
	t.Run("merge gate", func(t *testing.T) {
		task := enterMergeGate(t, st, ctx, "drift-gate", "reviewed-head", "", true)
		openPullRequest(t, st, ctx, task.ID, 31, "other-head")
		before := task.State
		assertDrift(t, task.ID, "reviewed-head", mergedPull(task, 31, "other-head", "landed-other", "github-operator"))
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != before {
			t.Fatalf("state=%s err=%v", current.State, err)
		}
	})
	t.Run("approved", func(t *testing.T) {
		task := core.Task{
			ID: "drift-approved", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/drift-approved",
			State: core.TaskApproved, ReviewedHeadSHA: "reviewed-head", ApprovedHeadSHA: "reviewed-head", CreatedAt: time.Now().UTC(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		openPullRequest(t, st, ctx, task.ID, 32, "other-head")
		assertDrift(t, task.ID, "reviewed-head", mergedPull(task, 32, "other-head", "landed-other", "github-operator"))
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != core.TaskApproved {
			t.Fatalf("state=%s err=%v", current.State, err)
		}
	})
	t.Run("already merged writes nothing", func(t *testing.T) {
		task := core.Task{
			ID: "drift-merged", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/drift-merged",
			State: core.TaskMerged, ReviewedHeadSHA: "reviewed-head", ApprovedHeadSHA: "reviewed-head", CreatedAt: time.Now().UTC(),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		openPullRequest(t, st, ctx, task.ID, 33, "other-head")
		accepted, err := d.ReconcileObservedPullRequest(ctx, "app", "acme/app", task.ID, mergedPull(task, 33, "other-head", "landed-other", "github-operator"))
		if err != nil || accepted {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 0 {
			t.Fatalf("drift events=%d", count)
		}
	})
}

func TestReconcileMergeReadinessReconcilesGateOnApprovedMergedPR(t *testing.T) {
	ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
	if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
		t.Fatal(err)
	}
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 41, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "approved-head", MergeCommitSHA: "landed", MergedBy: "github-operator"}, nil
	}
	forbidMergeCalls(t, d)
	reconciled, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || reconciled != 1 || views != 1 {
		t.Fatalf("reconciled=%d views=%d err=%v", reconciled, views, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if reconciledPayload(t, st, ctx, task.ID)["result"] != "merged_outside_conveyor" {
		t.Fatal("result missing")
	}
}

func TestReconcileMergeReadinessReconcilesMergeGateAwaitingMergedPR(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := enterMergeGate(t, st, ctx, "tick-gate", "reviewed-head", "", true)
	d := newForgeDispatcher(st)
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return githubtrigger.PullRequest{Number: 51, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "reviewed-head", MergeCommitSHA: "landed", MergedBy: "github-operator"}, nil
	}
	forbidMergeCalls(t, d)
	reconciled, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || reconciled != 1 || views != 1 {
		t.Fatalf("reconciled=%d views=%d err=%v", reconciled, views, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || current.GateKind != "" {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if reconciledPayload(t, st, ctx, task.ID)["result"] != "merged_outside_conveyor" {
		t.Fatal("result missing")
	}
	assertNoApprovalBound(t, st, ctx, task.ID)

	t.Run("merged without a merge commit reads UNKNOWN", func(t *testing.T) {
		ctx := forgeReconcileCtx()
		st := store.NewMemory()
		task := enterMergeGate(t, st, ctx, "tick-no-commit", "reviewed-head", "", true)
		d := newForgeDispatcher(st)
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 52, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "reviewed-head", MergedBy: "github-operator"}, nil
		}
		forbidMergeCalls(t, d)
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "UNKNOWN" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 0 {
			t.Fatalf("reconciled=%d err=%v", reconciled, err)
		}
		assertStillAtMergeGate(t, st, ctx, task.ID)
	})
}

func TestReadMergeReadinessMergedPRAtOtherHeadRecordsDriftNoRefresh(t *testing.T) {
	assertNoRefresh := func(t *testing.T, current core.Task, st store.Store, ctx context.Context, boundBefore int) {
		t.Helper()
		if current.ApprovalStale || current.State == core.TaskQueued {
			t.Fatalf("refreshed task=%+v", current)
		}
		if bound, _ := st.CountEvents(ctx, current.ID, "approval.bound"); bound != boundBefore {
			t.Fatalf("approval.bound=%d before=%d", bound, boundBefore)
		}
		if blocked, _ := st.CountEvents(ctx, current.ID, "merge.blocked"); blocked != 0 {
			t.Fatalf("merge.blocked=%d", blocked)
		}
		orders, err := st.ListTaskWorkOrders(ctx, current.ID)
		if err != nil || len(orders) != 0 {
			t.Fatalf("orders=%+v err=%v", orders, err)
		}
	}
	t.Run("approved", func(t *testing.T) {
		ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewDelta, true)
		if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
			t.Fatal(err)
		}
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 61, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "other-head", MergeCommitSHA: "landed"}, nil
		}
		forbidMergeCalls(t, d)
		boundBefore, _ := st.CountEvents(ctx, task.ID, "approval.bound")
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "MERGED_HEAD_MISMATCH" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 1 {
			t.Fatalf("drift events=%d", count)
		}
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != core.TaskApproved {
			t.Fatalf("task=%+v err=%v", current, err)
		}
		assertNoRefresh(t, current, st, ctx, boundBefore)
		repeat, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || repeat.State != "MERGED_HEAD_MISMATCH" {
			t.Fatalf("repeat=%+v err=%v", repeat, err)
		}
		if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 1 {
			t.Fatalf("repeat drift events=%d", count)
		}
	})
	t.Run("merge gate", func(t *testing.T) {
		ctx := forgeReconcileCtx()
		st := store.NewMemory()
		task := enterMergeGate(t, st, ctx, "readiness-drift", "reviewed-head", "", true)
		d := newForgeDispatcher(st)
		d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
			return githubtrigger.PullRequest{Number: 62, State: "closed", Merged: true, Mergeable: "CONFLICTING", HeadSHA: "other-head", MergeCommitSHA: "landed"}, nil
		}
		forbidMergeCalls(t, d)
		readiness, err := d.ReadMergeReadiness(ctx, task)
		if err != nil || readiness.State != "MERGED_HEAD_MISMATCH" {
			t.Fatalf("readiness=%+v err=%v", readiness, err)
		}
		current, err := st.GetTask(ctx, task.ID)
		if err != nil || current.State != core.TaskAwaiting {
			t.Fatalf("task=%+v err=%v", current, err)
		}
		assertNoRefresh(t, current, st, ctx, 0)
	})
}

// A readiness read at the merge gate answers what GitHub reports at the
// reviewed head, or UNKNOWN while a conflict fix is active, and changes
// nothing (DEC-271; component-submission-merge rule 7).
func TestReadMergeReadinessAwaitingGateIsReadOnlyWhenUnmerged(t *testing.T) {
	for _, tc := range []struct {
		name, label, want string
		pr                githubtrigger.PullRequest
		activeFix         bool
	}{
		// A head other than the reviewed head is STALE before any
		// mergeability answer (DEC-271).
		{name: "CONFLICTING", want: "STALE", pr: githubtrigger.PullRequest{Number: 71, State: "open", Mergeable: "CONFLICTING", HeadSHA: "other-head"}},
		{name: "MERGEABLE", want: "STALE", pr: githubtrigger.PullRequest{Number: 72, State: "open", Mergeable: "MERGEABLE", HeadSHA: "other-head"}},
		{name: "reviewed-MERGEABLE", want: "MERGEABLE", pr: githubtrigger.PullRequest{Number: 73, State: "open", Mergeable: "MERGEABLE", HeadSHA: "reviewed-head"}},
		{name: "reviewed-CONFLICTING", want: "CONFLICTING", pr: githubtrigger.PullRequest{Number: 74, State: "open", Mergeable: "CONFLICTING", HeadSHA: "reviewed-head"}},
		{name: "reviewed-empty", want: "UNKNOWN", pr: githubtrigger.PullRequest{Number: 75, State: "open", HeadSHA: "reviewed-head"}},
		{name: "reviewed-MERGEABLE-active-fix", label: "active fix", want: "UNKNOWN", activeFix: true, pr: githubtrigger.PullRequest{Number: 76, State: "open", Mergeable: "MERGEABLE", HeadSHA: "reviewed-head"}},
	} {
		label := tc.label
		if label == "" {
			label = tc.name
		}
		t.Run(tc.name, func(t *testing.T) {
			ctx := forgeReconcileCtx()
			st := store.NewMemory()
			task := enterMergeGate(t, st, ctx, "readonly-"+tc.name, "reviewed-head", "", true)
			wantOrders := 0
			if tc.activeFix {
				wantOrders = 1
				job := core.Job{ID: task.ID + "-fix", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
				if err := st.CreateJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict"}); err != nil {
					t.Fatal(err)
				}
			}
			before := gateProofRead(t, st, ctx, task.ID)
			if len(before.Orders) != wantOrders {
				t.Fatalf("orders before the read=%+v, want %d", before.Orders, wantOrders)
			}
			if tc.activeFix {
				if fix := before.Orders[0]; fix.ID != task.ID+"-fix" || fix.Stage != core.StageImplement || fix.State != core.WorkOrderQueued || fix.ReasonCode != "merge-conflict" {
					t.Fatalf("active fix order=%+v", fix)
				}
			}
			d := newForgeDispatcher(st)
			type pullRead struct {
				repo, branch string
				pr           githubtrigger.PullRequest
			}
			var reads []pullRead
			d.ViewPullRequest = func(_ context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
				reads = append(reads, pullRead{repo, branch, tc.pr})
				return tc.pr, nil
			}
			forbidMergeCalls(t, d)
			readiness, err := d.ReadMergeReadiness(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			if len(reads) != 1 || reads[0].repo != "acme/app" || reads[0].branch != task.Branch || reads[0].pr.HeadSHA != tc.pr.HeadSHA || reads[0].pr.Mergeable != tc.pr.Mergeable || readiness.HeadSHA != tc.pr.HeadSHA {
				t.Fatalf("%s: pull request reads=%+v readiness=%+v, want one read of %s at %s answering %q", label, reads, readiness, task.Branch, tc.pr.HeadSHA, tc.pr.Mergeable)
			}
			if readiness.State != tc.want {
				t.Fatalf("%s: want %s, got readiness=%+v", label, tc.want, readiness)
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ApprovalStale {
				t.Fatalf("read left merge gate: want awaiting at merge_approval and not stale, got task=%+v err=%v", current, err)
			}
			for _, kind := range []string{"approval.bound", "merge.blocked", "merge.failed", "merge.reconciled"} {
				if count := gateProofCount(t, st, ctx, task.ID, kind); count != 0 {
					t.Fatalf("%s events=%d, want 0", kind, count)
				}
			}
			after := gateProofRead(t, st, ctx, task.ID)
			if len(after.Orders) != wantOrders {
				t.Fatalf("orders=%+v, want %d", after.Orders, wantOrders)
			}
			if !gateProofSame(before.Orders, after.Orders, before.OrdersText, after.OrdersText) {
				t.Fatalf("fix order list changed: got %s, want %s", after.OrdersText, before.OrdersText)
			}
			if !gateProofSame(before.Task, after.Task, before.TaskText, after.TaskText) {
				t.Fatalf("stored task changed: got %s, want %s", after.TaskText, before.TaskText)
			}
			if len(after.Approvals) != 0 || !gateProofSame(before.Approvals, after.Approvals, before.ApprovalsText, after.ApprovalsText) {
				t.Fatalf("approvals changed: got %s, want %s", after.ApprovalsText, before.ApprovalsText)
			}
			if stale := gateProofCount(t, st, ctx, task.ID, "approval.stale"); stale != 0 || after.commands(t, core.TaskRefreshReview) != 0 {
				t.Fatalf("approval.stale events=%d refresh.review commands=%d, want 0 of each", stale, after.commands(t, core.TaskRefreshReview))
			}
		})
	}

	// Each control records what the rows above require to be absent, so the
	// same readers are seen to report it.
	t.Run("control moved-head act", func(t *testing.T) {
		ctx, st, task, d, _ := gateRefreshFixture(t, "readonly-control-moved")
		before := gateProofRead(t, st, ctx, task.ID)
		var notReady *ErrGateMergeNotReady
		if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.As(err, &notReady) || notReady.Refresh != GateRefreshStarted {
			t.Fatalf("err=%v, want a started refresh", err)
		}
		after := gateProofRead(t, st, ctx, task.ID)
		if stale := gateProofCount(t, st, ctx, task.ID, "approval.stale"); stale != 1 || after.commands(t, core.TaskRefreshReview) != 1 || !after.Task.ApprovalStale || after.Task.State != core.TaskQueued ||
			gateProofSame(before.Task, after.Task, before.TaskText, after.TaskText) || gateProofSame(before.Orders, after.Orders, before.OrdersText, after.OrdersText) {
			t.Fatalf("approval.stale=%d refresh.review=%d task=%s orders=%s, want one of each, a stale queued task, and a new order", stale, after.commands(t, core.TaskRefreshReview), after.TaskText, after.OrdersText)
		}
	})
	t.Run("control successful act", func(t *testing.T) {
		ctx, st, task, d, _ := gateMergeFixture(t, "readonly-control-merged")
		if _, err := d.MergeAtGate(ctx, task, gateOperator); err != nil {
			t.Fatal(err)
		}
		if bound := gateProofCount(t, st, ctx, task.ID, "approval.bound"); bound != 1 {
			t.Fatalf("approval.bound events=%d, want 1", bound)
		}
	})
	t.Run("control failed request", func(t *testing.T) {
		ctx, st, task, d, forge := gateMergeFixture(t, "readonly-control-failed")
		forge.answer = func(*githubtrigger.PullRequest) error { return errors.New("connection reset") }
		if _, err := d.MergeAtGate(ctx, task, gateOperator); !errors.Is(err, ErrGateMergeUnconfirmed) {
			t.Fatalf("err=%v", err)
		}
		if failed := gateProofCount(t, st, ctx, task.ID, "merge.failed"); failed != 1 {
			t.Fatalf("merge.failed events=%d, want 1", failed)
		}
	})
	t.Run("control merge outside Conveyor", func(t *testing.T) {
		ctx, st, task, d, forge := gateMergeFixture(t, "readonly-control-outside")
		observeOutside(t, ctx, d, forge, task.ID)
		if reconciled := gateProofCount(t, st, ctx, task.ID, "merge.reconciled"); reconciled != 1 {
			t.Fatalf("merge.reconciled events=%d, want 1", reconciled)
		}
	})
	t.Run("control seeded block", func(t *testing.T) {
		ctx, st, task, _, _ := gateMergeFixture(t, "readonly-control-blocked")
		if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"reason_code": "merge-conflict"})}); err != nil {
			t.Fatal(err)
		}
		if blocked := gateProofCount(t, st, ctx, task.ID, "merge.blocked"); blocked != 1 {
			t.Fatalf("merge.blocked events=%d, want 1", blocked)
		}
	})
	t.Run("control enforcing act", func(t *testing.T) {
		ctx, st, task, d, _ := riskGateFixture(t, "readonly-control-approval", riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
		before := gateProofRead(t, st, ctx, task.ID)
		if _, err := d.MergeAtGate(ctx, task, gateOperator); err != nil {
			t.Fatal(err)
		}
		after := gateProofRead(t, st, ctx, task.ID)
		if len(before.Approvals) != 0 || len(after.Approvals) != 1 || after.Approvals[0].UserID != "usr-approver" || gateProofSame(before.Approvals, after.Approvals, before.ApprovalsText, after.ApprovalsText) {
			t.Fatalf("approvals=%s then %s, want none then one by usr-approver", before.ApprovalsText, after.ApprovalsText)
		}
	})
}

func TestReconcileMergeReadinessSkipsNonMergeAwaitingGates(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := core.Task{
		ID: "job-failure-merged", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/job-failure-merged",
		State: core.TaskAwaiting, GateKind: core.GateKindJobFailure, ReviewedHeadSHA: "reviewed-head", CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	d := newForgeDispatcher(st)
	views := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		return mergedPull(task, 81, "reviewed-head", "landed", "github-operator"), nil
	}
	forbidMergeCalls(t, d)
	reconciled, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || reconciled != 0 || views != 0 {
		t.Fatalf("reconciled=%d views=%d err=%v", reconciled, views, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskAwaiting {
		t.Fatalf("task=%+v err=%v", current, err)
	}
}

func TestReconcileMergeReadinessGateOnNotStarvedByErrors(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	now := time.Now().UTC()
	gateOff := core.Task{
		ID: "gate-off-error", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/gate-off-error",
		State: core.TaskApproved, ApprovedHeadSHA: "off-head", ReviewedHeadSHA: "off-head", CreatedAt: now,
	}
	viewErrTask := core.Task{
		ID: "gate-on-view-error", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/gate-on-view-error",
		State: core.TaskApproved, MergeApproval: true, ApprovedHeadSHA: "view-head", ReviewedHeadSHA: "view-head", CreatedAt: now.Add(-time.Minute),
	}
	success := core.Task{
		ID: "gate-on-success", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/gate-on-success",
		State: core.TaskApproved, MergeApproval: true, ApprovedHeadSHA: "success-head", ReviewedHeadSHA: "success-head", CreatedAt: now.Add(-2 * time.Minute),
	}
	for _, task := range []core.Task{gateOff, viewErrTask, success} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	d := newForgeDispatcher(st)
	d.ViewPullRequest = func(_ context.Context, _ string, branch string) (githubtrigger.PullRequest, error) {
		switch branch {
		case gateOff.Branch:
			return githubtrigger.PullRequest{Number: 91, State: "open", Mergeable: "MERGEABLE", HeadSHA: "off-head"}, nil
		case viewErrTask.Branch:
			return githubtrigger.PullRequest{}, errors.New("gate-on view failed")
		case success.Branch:
			return githubtrigger.PullRequest{Number: 93, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: "success-head", MergeCommitSHA: "landed", MergedBy: "github-operator"}, nil
		default:
			t.Fatalf("unexpected branch %s", branch)
			return githubtrigger.PullRequest{}, nil
		}
	}
	gateOffMerges := 0
	d.RequestMerge = func(_ context.Context, _ string, number int) error {
		gateOffMerges++
		if number != 91 {
			t.Fatalf("RequestMerge number=%d", number)
		}
		return errors.New("gate-off merge failed")
	}
	d.RequestMergeWithCredential = func(context.Context, string, int, string) error {
		t.Fatal("RequestMergeWithCredential called")
		return nil
	}
	_, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || gateOffMerges != 1 {
		t.Fatalf("error=%v gate-off merges=%d", err, gateOffMerges)
	}
	current, getErr := st.GetTask(ctx, success.ID)
	if getErr != nil || current.State != core.TaskMerged {
		t.Fatalf("success task=%+v err=%v", current, getErr)
	}
}

func TestReconcileMergeReadinessGateOnSweepDoesNotDispatchOrRefresh(t *testing.T) {
	for _, pr := range []githubtrigger.PullRequest{
		{Number: 101, State: "open", Mergeable: "CONFLICTING", HeadSHA: "approved-head"},
		{Number: 102, State: "open", Mergeable: "MERGEABLE", HeadSHA: "moved-head"},
	} {
		t.Run(pr.Mergeable, func(t *testing.T) {
			ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
			if err := st.BindTaskApproval(ctx, task.ID, "approved-head"); err != nil {
				t.Fatal(err)
			}
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) { return pr, nil }
			forbidMergeCalls(t, d)
			if reconciled, err := d.ReconcileMergeReadiness(ctx); err != nil || reconciled != 0 {
				t.Fatalf("reconciled=%d err=%v", reconciled, err)
			}
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil || len(orders) != 0 {
				t.Fatalf("orders=%+v err=%v", orders, err)
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != core.TaskApproved || current.ApprovalStale || current.ApprovedHeadSHA != "approved-head" {
				t.Fatalf("task=%+v err=%v", current, err)
			}
			if count, _ := st.CountEvents(ctx, task.ID, "merge.blocked"); count != 0 {
				t.Fatalf("merge.blocked events=%d", count)
			}
		})
	}
}

func TestApproveAtMergeGateOnMergedPullRequestEndsMerged(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := enterMergeGate(t, st, ctx, "approve-merged", "reviewed-head", "", true)
	d := newForgeDispatcher(st)
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return mergedPull(task, 111, "reviewed-head", "landed", "github-operator"), nil
	}
	forbidMergeCalls(t, d)
	if err := d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"}); err != nil {
		t.Fatal(err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged || current.ApprovedHeadSHA != "reviewed-head" {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if reconciledPayload(t, st, ctx, task.ID)["result"] != "merged_outside_conveyor" {
		t.Fatal("result missing")
	}

	t.Run("already merged before the lock", func(t *testing.T) {
		merged := core.Task{
			ID: "approve-already-merged", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/approve-already-merged",
			State: core.TaskMerged, ReviewedHeadSHA: "reviewed-head", ApprovedHeadSHA: "reviewed-head", MergeApproval: true, CreatedAt: time.Now().UTC(),
		}
		if err := st.CreateTask(ctx, merged); err != nil {
			t.Fatal(err)
		}
		err := d.HandleIntervention(ctx, merged, core.Job{}, core.Intervention{TaskID: merged.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
		var invalid *core.ErrInvalidTransition
		if !errors.As(err, &invalid) {
			t.Fatalf("err=%v", err)
		}
		for _, kind := range []string{"intervention.approve", "intervention.approve_review"} {
			if count, _ := st.CountEvents(ctx, merged.ID, kind); count != 0 {
				t.Fatalf("%s events=%d", kind, count)
			}
		}
		if count, _ := st.CountEvents(ctx, merged.ID, "approval.bound"); count != 0 {
			t.Fatalf("approval events=%d", count)
		}
	})
}

func TestApproveAtMergeGateUnmergedOrUnreadableStaysApproved(t *testing.T) {
	cases := []struct {
		name string
		pr   githubtrigger.PullRequest
		err  error
	}{
		{name: "open", pr: githubtrigger.PullRequest{Number: 121, State: "open", Mergeable: "MERGEABLE", HeadSHA: "reviewed-head"}},
		{name: "no-commit", pr: githubtrigger.PullRequest{Number: 123, State: "closed", Merged: true, HeadSHA: "reviewed-head"}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ctx := forgeReconcileCtx()
			st := store.NewMemory()
			task := enterMergeGate(t, st, ctx, "approve-"+test.name, "reviewed-head", "", true)
			d := newForgeDispatcher(st)
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return test.pr, test.err
			}
			forbidMergeCalls(t, d)
			if err := d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"}); err != nil {
				t.Fatal(err)
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != core.TaskApproved || current.ApprovedHeadSHA != "reviewed-head" {
				t.Fatalf("task=%+v err=%v", current, err)
			}
			if count, _ := st.CountEvents(ctx, task.ID, "merge.reconciled"); count != 0 {
				t.Fatalf("reconciled events=%d", count)
			}
		})
	}
}

// TestApproveAtMergeGateUnreadableRecordsNothing: an approve at the merge
// approval gate reads the pull request head before any write, and an
// unreadable pull request or head fails closed. The task stays at the gate
// with no intervention, approval, or refresh (req-review-gates-evidence
// AC-4.7).
func TestApproveAtMergeGateUnreadableRecordsNothing(t *testing.T) {
	for _, test := range []struct {
		name string
		pr   githubtrigger.PullRequest
		err  error
	}{
		{name: "unreadable", err: errors.New("github unavailable")},
		{name: "no-head", pr: githubtrigger.PullRequest{Number: 122, State: "open", Mergeable: "MERGEABLE"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := forgeReconcileCtx()
			st := store.NewMemory()
			task := enterMergeGate(t, st, ctx, "approve-"+test.name, "reviewed-head", "", true)
			d := newForgeDispatcher(st)
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return test.pr, test.err
			}
			forbidMergeCalls(t, d)
			err := d.HandleIntervention(ctx, task, core.Job{}, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ReasonCode: "approved"})
			var notReady *ErrGateMergeNotReady
			if !errors.As(err, &notReady) || notReady.State != "UNKNOWN" || notReady.Refresh != "" {
				t.Fatalf("err=%v", err)
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil || current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval || current.ApprovedHeadSHA != "" || current.ApprovalStale {
				t.Fatalf("task=%+v err=%v", current, err)
			}
			for _, kind := range []string{"intervention.approve", "approval.bound", "approval.stale"} {
				if count, _ := st.CountEvents(ctx, task.ID, kind); count != 0 {
					t.Fatalf("%s events=%d", kind, count)
				}
			}
		})
	}
}

func TestGateOffRunningAlreadyMergedUsesWriter(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := core.Task{
		ID: "running-merged", Workspace: "test", Repo: "app", Branch: "conveyor/running-merged",
		State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1, ApprovedHeadSHA: "accepted-head", CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"verdict": "approve", "approved_head_sha": "accepted-head"})}); err != nil {
		t.Fatal(err)
	}
	d := newForgeDispatcher(st)
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 44, State: "closed", Merged: true, HeadSHA: "accepted-head", MergedBy: "github-operator"}, nil
	}
	forbidMergeCalls(t, d)
	reconciled, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || reconciled != 1 {
		t.Fatalf("reconciled=%d err=%v", reconciled, err)
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskMerged {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	if reconciledPayload(t, st, ctx, task.ID)["result"] != "already_merged" {
		t.Fatal("already_merged result missing")
	}
}

func TestReadMergeReadinessMergedTaskDoesNotRewriteDrift(t *testing.T) {
	ctx := forgeReconcileCtx()
	st := store.NewMemory()
	task := core.Task{
		ID: "already-merged", Workspace: "test", Repo: "app", Branch: "conveyor/already-merged",
		State: core.TaskMerged, ReviewedHeadSHA: "reviewed-head", CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.failed", Payload: core.JSONPayload(map[string]any{"reason_code": "merged_head_mismatch", "pull_request": 8, "merged_head_sha": "other", "merge_commit_sha": "landed"})}); err != nil {
		t.Fatal(err)
	}
	d := newForgeDispatcher(st)
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 8, State: "closed", Merged: true, HeadSHA: "other", MergeCommitSHA: "landed"}, nil
	}
	readiness, err := d.ReadMergeReadiness(ctx, task)
	if err != nil || readiness.State != "MERGED" {
		t.Fatalf("readiness=%+v err=%v", readiness, err)
	}
	if count, _ := st.CountEvents(ctx, task.ID, "merge.failed"); count != 1 {
		t.Fatalf("drift events=%d", count)
	}
}

// The merge-readiness sweep selects only the states its two passes act on. A
// workspace dominated by finished tasks with long histories yields the same
// merge, and the sweep reads no terminal task row or history other than the
// task it merged (component-runtime, Reconcile tick).
func TestReconcileMergeReadinessSkipsTerminalHistory(t *testing.T) {
	ctx, st, task, d := approvedMergeFixture(t, "acme/app")
	terminal := storetest.SeedTerminalHistory(t, st, ctx, "test", "app", 40, 20)
	parked := core.Task{ID: "parked-task", Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/parked-task", State: core.TaskParked, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, parked); err != nil {
		t.Fatal(err)
	}
	views, merges := 0, 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		views++
		if views == 1 {
			return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: "MERGEABLE", BaseSHA: "base-sha", HeadSHA: "head-sha"}, nil
		}
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "closed", Merged: true, BaseSHA: "base-sha", HeadSHA: "head-sha"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error { merges++; return nil }
	recorder := storetest.NewReadRecorder(st)
	d.Store = recorder
	reconciled, err := d.ReconcileMergeReadiness(ctx)
	if err != nil || reconciled != 1 || merges != 1 {
		t.Fatalf("reconciled=%d merges=%d err=%v", reconciled, merges, err)
	}
	if current, getErr := st.GetTask(ctx, task.ID); getErr != nil || current.State != core.TaskMerged {
		t.Fatalf("task=%+v err=%v", current, getErr)
	}
	recorder.RequireNoTerminalReads(t, terminal, task.ID)
	if _, read := recorder.TaskRowState(parked.ID); read {
		t.Fatal("sweep read the parked task, which neither pass acts on")
	}
}
