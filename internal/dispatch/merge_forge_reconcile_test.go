package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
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

// backgroundPairHead is the approved commit of every seeded background task.
const backgroundPairHead = "approved-head"

// backgroundPairFixture records, in one trace, each step a readiness read
// takes: the ask for the task lock, the lock, the pull request read, a check
// read, a merge request, and each store write that a read can make.
type backgroundPairFixture struct {
	ctx context.Context
	raw store.Store
	d   *Dispatcher

	mu      sync.Mutex
	steps   []string
	filters []store.TaskFilter
	pulls   map[string]githubtrigger.PullRequest
	readErr map[string]error
	seeded  int
	now     time.Time
	// createErr answers the creation of a task's conflict fix.
	createErr func(taskID string) error
	// beforeLock runs once per call, before the lock of the task is taken, so
	// a test changes the task between the list and the locked read.
	beforeLock func(taskID string)
	// afterLock runs after the lock of the task is released.
	afterLock func(taskID string)
}

// backgroundPairStore is the fixture's store, which records on the way.
type backgroundPairStore struct {
	mergeIdentityStore
	f *backgroundPairFixture
}

func (f *backgroundPairFixture) step(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.steps = append(f.steps, fmt.Sprintf(format, args...))
}

// take returns the steps since the last take.
func (f *backgroundPairFixture) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	steps := f.steps
	f.steps = nil
	return steps
}

func (s *backgroundPairStore) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	s.f.mu.Lock()
	s.f.filters = append(s.f.filters, filter)
	s.f.mu.Unlock()
	return s.mergeIdentityStore.ListTasksFiltered(ctx, filter)
}

func (s *backgroundPairStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	s.f.step("ask %s", taskID)
	if s.f.beforeLock != nil {
		s.f.beforeLock(taskID)
	}
	err := s.mergeIdentityStore.WithTaskSideEffectLock(ctx, taskID, func(lockedCtx context.Context) error {
		s.f.step("lock %s", taskID)
		return fn(lockedCtx)
	})
	if s.f.afterLock != nil {
		s.f.afterLock(taskID)
	}
	return err
}

func (s *backgroundPairStore) AppendEvent(ctx context.Context, event core.Event) error {
	s.f.step("%s %s", event.Kind, event.TaskID)
	return s.mergeIdentityStore.AppendEvent(ctx, event)
}

func (s *backgroundPairStore) BindTaskApproval(ctx context.Context, taskID, head string) error {
	s.f.step("bind %s", taskID)
	return s.mergeIdentityStore.BindTaskApproval(ctx, taskID, head)
}

func (s *backgroundPairStore) SkipTaskRefresh(ctx context.Context, taskID, head, reason string) error {
	s.f.step("skip-refresh %s", taskID)
	return s.mergeIdentityStore.SkipTaskRefresh(ctx, taskID, head, reason)
}

func (s *backgroundPairStore) MarkTaskApprovalStale(ctx context.Context, taskID, approvedHead, newHead, scope, reason string) (bool, error) {
	s.f.step("stale %s", taskID)
	return s.mergeIdentityStore.MarkTaskApprovalStale(ctx, taskID, approvedHead, newHead, scope, reason)
}

func (s *backgroundPairStore) CreateConflictFixCommand(ctx context.Context, lease taskops.TaskLease, request store.ConflictFixRequest) (store.ConflictFixResult, error) {
	s.f.step("create %s", request.TaskID)
	if s.f.createErr != nil {
		if err := s.f.createErr(request.TaskID); err != nil {
			return store.ConflictFixResult{}, err
		}
	}
	return s.mergeIdentityStore.CreateConflictFixCommand(ctx, lease, request)
}

// wrapBackgroundPair records every step that d takes on st.
func wrapBackgroundPair(ctx context.Context, st store.Store, d *Dispatcher) *backgroundPairFixture {
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	f := &backgroundPairFixture{ctx: ctx, raw: st, d: d, pulls: map[string]githubtrigger.PullRequest{}, readErr: map[string]error{},
		now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	d.Store = &backgroundPairStore{mergeIdentityStore{st}, f}
	d.Now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	d.ViewPullRequest = func(_ context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		f.step("read %s %s", repo, strings.TrimPrefix(branch, "conveyor/"))
		f.mu.Lock()
		defer f.mu.Unlock()
		pr, known := f.pulls[branch]
		if err := f.readErr[branch]; err != nil {
			return githubtrigger.PullRequest{}, err
		}
		if !known {
			return githubtrigger.PullRequest{}, fmt.Errorf("unexpected read of %s %s", repo, branch)
		}
		return pr, nil
	}
	d.ReadCommitChecks = func(_ context.Context, _, sha string) (githubtrigger.CheckStatus, error) {
		f.step("checks %s", sha)
		return githubtrigger.CheckStatus{}, nil
	}
	merge := func(number int) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		for branch, pr := range f.pulls {
			if pr.Number == number {
				f.steps = append(f.steps, "merge "+strings.TrimPrefix(branch, "conveyor/"))
				pr.Merged, pr.State, pr.MergeCommitSHA = true, "closed", "landed"
				f.pulls[branch] = pr
			}
		}
		return nil
	}
	d.RequestMerge = func(_ context.Context, _ string, number int) error { return merge(number) }
	d.RequestMergeWithCredential = func(_ context.Context, _ string, number int, _ string) error { return merge(number) }
	return f
}

func newBackgroundPairFixture() *backgroundPairFixture {
	st := store.NewMemory()
	return wrapBackgroundPair(forgeReconcileCtx(), st, newForgeDispatcher(st))
}

// backgroundPairGate names the frozen merge gate of a seeded task.
type backgroundPairGate bool

const (
	backgroundPairOn  backgroundPairGate = true
	backgroundPairOff backgroundPairGate = false
)

// seed files an approved task. A later seed is older, so every store list
// returns the tasks in the order they were seeded.
func (f *backgroundPairFixture) seed(t *testing.T, id string, gate backgroundPairGate, edit ...func(*core.Task)) core.Task {
	t.Helper()
	f.seeded++
	task := core.Task{ID: id, Workspace: "test", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskApproved, MergeApproval: bool(gate),
		ApprovedHeadSHA: backgroundPairHead, ReviewedHeadSHA: backgroundPairHead, PolicyVersion: 1,
		SetupContract: config.PolicyContract{RefreshReview: config.RefreshReviewNone},
		CreatedAt:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(f.seeded) * time.Minute)}
	for _, change := range edit {
		change(&task)
	}
	if err := f.raw.CreateTask(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	stored, err := f.raw.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// seedHeld files an approved gate-off task whose enforced risk policy needs one
// person's approval, so its automatic merge is held.
func (f *backgroundPairFixture) seedHeld(t *testing.T, id string, edit ...func(*core.Task)) core.Task {
	t.Helper()
	policy := func(task *core.Task) { task.SetupContract.Risk = riskPolicyFor(riskpolicy.ModeEnforce) }
	f.seed(t, id, backgroundPairOff, append([]func(*core.Task){policy}, edit...)...)
	recordPathRating(t, f.raw, f.ctx, id, riskMergeCase{riskpolicy.ModeEnforce, riskpolicy.TierMedium, 0})
	// The first evaluation queues the policy status, which no case here watches.
	if err := f.d.SyncReviewPolicyStatus(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	f.take()
	stored, err := f.raw.GetTask(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// answer sets what GitHub says about the task's pull request.
func (f *backgroundPairFixture) answer(id, mergeable, head string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	branch := "conveyor/" + id
	number := f.pulls[branch].Number
	if number == 0 {
		number = 100 + len(f.pulls)
	}
	f.pulls[branch] = githubtrigger.PullRequest{Number: number, State: "open", Mergeable: mergeable, HeadSHA: head, BaseSHA: "base", HeadRef: branch}
}

// answerMerged says that GitHub merged pull request number at head, from the
// branch headRef.
func (f *backgroundPairFixture) answerMerged(id string, number int, head, headRef string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls["conveyor/"+id] = githubtrigger.PullRequest{Number: number, State: "closed", Merged: true, Mergeable: "UNKNOWN", HeadSHA: head, HeadRef: headRef, BaseSHA: "base", MergeCommitSHA: "landed", MergedBy: "github-operator"}
}

// failRead makes GitHub fail the task's pull request read; nil ends that.
func (f *backgroundPairFixture) failRead(id string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr["conveyor/"+id] = err
}

func (f *backgroundPairFixture) advance(by time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(by)
}

func (f *backgroundPairFixture) sweep(t *testing.T, want int) {
	t.Helper()
	// The steps and the record that the caller reads next say more, so a wrong
	// count does not end the test.
	if reconciled, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil || reconciled != want {
		t.Errorf("sweep reconciled=%d err=%v, want %d", reconciled, err, want)
	}
}

// record is the whole durable record of the tasks: the rows, orders, jobs,
// interventions, approvals, and events.
func (f *backgroundPairFixture) record(t *testing.T, ids ...string) string {
	t.Helper()
	var out strings.Builder
	for _, id := range ids {
		all := gateProofRead(t, f.raw, f.ctx, id)
		jobs, err := f.raw.ListJobs(f.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal([]any{all.Task, all.Orders, all.Approvals, all.Interventions, all.Events, jobs})
		if err != nil {
			t.Fatal(err)
		}
		out.Write(raw)
		out.WriteByte('\n')
	}
	return out.String()
}

func (f *backgroundPairFixture) requireUnchanged(t *testing.T, before string, ids ...string) {
	t.Helper()
	if after := f.record(t, ids...); after != before {
		t.Fatalf("the record changed:\n%s\nbefore:\n%s", after, before)
	}
}

func requireBackgroundPairSteps(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// backgroundPairFixSteps are the steps of a background read that starts a fix:
// one pull request read under the lock, then the blocked record, then the fix.
// No check read, merge request, binding, or refresh is among them.
func backgroundPairFixSteps(id string) []string {
	return []string{"ask " + id, "lock " + id, "read acme/app " + id, "merge.blocked " + id, "create " + id}
}

func backgroundPairReadSteps(id string) []string {
	return []string{"ask " + id, "lock " + id, "read acme/app " + id}
}

// requireFix checks the task's one conflict fix for the pair of the approved
// commit and head: the fix order, one blocked record, and the task moved to
// implementation with its approved commit kept and no refresh.
func (f *backgroundPairFixture) requireFix(t *testing.T, id, head string) {
	t.Helper()
	all := gateProofRead(t, f.raw, f.ctx, id)
	if all.Task.State != core.TaskQueued || all.Task.NextStage != core.StageImplement || all.Task.ApprovedHeadSHA != backgroundPairHead || all.Task.ApprovalStale || all.Task.RefreshHeadSHA != "" {
		t.Fatalf("task=%s", all.TaskText)
	}
	if len(all.Orders) != 1 || all.Orders[0].Stage != core.StageImplement || all.Orders[0].ReasonCode != "merge-conflict" ||
		all.Orders[0].BaselineSHA != backgroundPairHead || all.Orders[0].State != core.WorkOrderQueued {
		t.Fatalf("orders=%s", all.OrdersText)
	}
	blocked := all.payloads(t, "merge.blocked")
	if len(blocked) != 1 || blocked[0]["reason_code"] != "merge-conflict" || blocked[0]["approved_head"] != backgroundPairHead || blocked[0]["new_head"] != head {
		t.Fatalf("merge.blocked=%v", blocked)
	}
	for kind, want := range map[string]int{"merge.conflict_fix_dispatched": 1, "approval.stale": 0, "approval.bound": 0, "review.refresh_skipped": 0, "merge.requested": 0} {
		if got := len(all.payloads(t, kind)); got != want {
			t.Fatalf("%s=%d, want %d", kind, got, want)
		}
	}
}

// requireSpies proves that the steps which the assertions above found absent
// would have been recorded: an eligible gate-off task reaches the check read
// and the merge request, a person's read of a moved head skips the refresh and
// rebinds, and a person's read of a task with no approved commit binds one.
func (f *backgroundPairFixture) requireSpies(t *testing.T) {
	t.Helper()
	f.take()
	green := f.seed(t, "control-green", backgroundPairOff)
	f.answer(green.ID, "MERGEABLE", backgroundPairHead)
	if err := f.d.MergeApprovedTaskAutomatically(f.ctx, green); err != nil {
		t.Fatal(err)
	}
	moved := f.seed(t, "control-moved", backgroundPairOn)
	f.answer(moved.ID, "MERGEABLE", movedHead)
	unbound := f.seed(t, "control-unbound", backgroundPairOn, func(task *core.Task) { task.ApprovedHeadSHA = "" })
	f.answer(unbound.ID, "CONFLICTING", backgroundPairHead)
	for _, task := range []core.Task{moved, unbound} {
		if _, err := f.d.ReadMergeReadiness(f.ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	steps := f.take()
	for _, want := range []string{"checks " + backgroundPairHead, "merge " + green.ID, "skip-refresh " + moved.ID, "bind " + unbound.ID, "create " + unbound.ID} {
		if !slices.Contains(steps, want) {
			t.Fatalf("control steps=%v, want %q among them", steps, want)
		}
	}
	if current, err := f.raw.GetTask(f.ctx, moved.ID); err != nil || current.ApprovedHeadSHA != movedHead {
		t.Fatalf("a person's read of a moved head left task=%+v err=%v", current, err)
	}
}

// TestReconcileMergeReadinessGateOnSweepDoesNotDispatchOrRefresh: with the
// merge gate on, the sweep starts one conflict fix for a conflicting pull
// request, at the approved head or a moved one, and nothing else. A moved head
// without a conflict starts nothing, because its refresh waits for a person.
// The task leaves approved for implementation and keeps its approved commit.
func TestReconcileMergeReadinessGateOnSweepDoesNotDispatchOrRefresh(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   githubtrigger.PullRequest
		fix  bool
	}{
		{name: "CONFLICTING", pr: githubtrigger.PullRequest{Mergeable: "CONFLICTING", HeadSHA: backgroundPairHead}, fix: true},
		{name: "MERGEABLE", pr: githubtrigger.PullRequest{Mergeable: "MERGEABLE", HeadSHA: movedHead}},
		{name: "CONFLICTING moved head", pr: githubtrigger.PullRequest{Mergeable: "CONFLICTING", HeadSHA: movedHead}, fix: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, task, d := approvedMergeFixtureWithScopeAndGate(t, "acme/app", config.RefreshReviewNone, true)
			if err := st.BindTaskApproval(ctx, task.ID, backgroundPairHead); err != nil {
				t.Fatal(err)
			}
			bound := gateProofCount(t, st, ctx, task.ID, "approval.bound")
			f := wrapBackgroundPair(ctx, st, d)
			f.answer(task.ID, tc.pr.Mergeable, tc.pr.HeadSHA)
			before := f.record(t, task.ID)
			if !tc.fix {
				f.sweep(t, 0)
				requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
				f.requireUnchanged(t, before, task.ID)
			} else {
				f.sweep(t, 1)
				requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(task.ID)...)
				all := gateProofRead(t, st, ctx, task.ID)
				if all.Task.State != core.TaskQueued || all.Task.NextStage != core.StageImplement || all.Task.ApprovedHeadSHA != backgroundPairHead || all.Task.ApprovalStale {
					t.Fatalf("task=%s", all.TaskText)
				}
				if len(all.Orders) != 1 || all.Orders[0].Stage != core.StageImplement || all.Orders[0].ReasonCode != "merge-conflict" || all.Orders[0].BaselineSHA != backgroundPairHead {
					t.Fatalf("orders=%s", all.OrdersText)
				}
				if blocked := all.payloads(t, "merge.blocked"); len(blocked) != 1 || blocked[0]["approved_head"] != backgroundPairHead || blocked[0]["new_head"] != tc.pr.HeadSHA {
					t.Fatalf("merge.blocked=%v", blocked)
				}
				if now := gateProofCount(t, st, ctx, task.ID, "approval.bound"); now != bound {
					t.Fatalf("approval.bound events=%d, want %d", now, bound)
				}
				// The task left approved, so a second sweep finds nothing to do.
				before = f.record(t, task.ID)
				f.sweep(t, 0)
				requireBackgroundPairSteps(t, f.take())
				f.requireUnchanged(t, before, task.ID)
			}
			f.requireSpies(t)
		})
	}
}

// TestBackgroundPairTimed: a fire of the timed fallback starts the one fix of
// a gate-on approved task, and the next fire starts no second one.
func TestBackgroundPairTimed(t *testing.T) {
	fallback := newFallbackFixture(t)
	f := wrapBackgroundPair(fallback.ctx, fallback.st, fallback.fallback.Dispatcher)
	task := f.seed(t, "timed", backgroundPairOn)
	openPullRequest(t, f.raw, f.ctx, task.ID, 100, backgroundPairHead)
	f.answer(task.ID, "CONFLICTING", backgroundPairHead)
	if s := fallback.run(); !s.armed {
		t.Fatalf("start step=%+v", s)
	}
	if _, fired := fallback.advance(time.Minute); !fired {
		t.Fatal("the fallback did not fire")
	}
	// The fire's own pull request pass reads and then locks. It follows the sweep.
	pass := []string{"read acme/app " + task.ID, "ask " + task.ID, "lock " + task.ID}
	requireBackgroundPairSteps(t, f.take(), append(backgroundPairFixSteps(task.ID), pass...)...)
	f.requireFix(t, task.ID, backgroundPairHead)
	before := f.record(t, task.ID)
	if _, fired := fallback.advance(time.Minute); !fired {
		t.Fatal("the fallback did not fire again")
	}
	requireBackgroundPairSteps(t, f.take(), pass...)
	f.requireUnchanged(t, before, task.ID)
	f.requireSpies(t)
}

// TestBackgroundPairStart: a start reads each task's pull request once across
// both passes and starts the fix from that one read. A creation that fails
// leaves no partial order, is logged, and is not read again; a rate limit in
// it ends the start's reads with one line.
func TestBackgroundPairStart(t *testing.T) {
	refused := errors.New("order creation unavailable")
	limitLine := `level=error msg="start-up GitHub reads stopped: GitHub rate limit exhausted" workspace=test reset_at=2026-11-03T07:00:00Z err=API rate limit exceeded`
	failed := append(backgroundPairFixSteps("first"), "merge.conflict_dispatch_failed first")
	// The pull request pass reads first and then locks.
	pass := []string{"read acme/app waiting", "ask waiting", "lock waiting"}
	for _, tc := range []struct {
		name             string
		create, view     error
		steps            []string
		fixed            []string
		logged, standard []string
	}{
		{name: "success", steps: slices.Concat(backgroundPairFixSteps("first"), backgroundPairFixSteps("second"), pass), fixed: []string{"first", "second"}},
		{name: "creation fails", create: refused, steps: slices.Concat(failed, backgroundPairFixSteps("second"), pass), fixed: []string{"second"},
			standard: []string{"[task first] gate-on merge readiness: order creation unavailable"}},
		{name: "creation is rate limited", create: startupPRLimit(), steps: failed, logged: []string{limitLine}},
		{name: "lookup is rate limited", view: startupPRLimit(), steps: backgroundPairReadSteps("first"), logged: []string{limitLine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			for _, id := range []string{"first", "second"} {
				f.seed(t, id, backgroundPairOn)
				f.answer(id, "CONFLICTING", backgroundPairHead)
			}
			// The pull request pass reads this one, which shows that it ran.
			f.seed(t, "waiting", backgroundPairOn, func(task *core.Task) {
				task.State, task.NextStage, task.ApprovedHeadSHA, task.ReviewedHeadSHA = core.TaskQueued, core.StageImplement, "", ""
			})
			openPullRequest(t, f.raw, f.ctx, "waiting", 9, "waiting-head")
			f.answer("waiting", "MERGEABLE", "waiting-head")
			f.failRead("first", tc.view)
			f.createErr = func(id string) error {
				if id == "first" {
					return tc.create
				}
				return nil
			}
			logged, standard, slept := &lines{}, &lines{}, 0
			startupPRProcessLog(t, standard)
			checks := &StartupChecks{Dispatcher: f.d, Logf: logged.logf, Sleep: func(ctx context.Context, _ time.Duration) error { slept++; return ctx.Err() }}
			checks.RunGitHub(f.ctx, []string{"test"})
			checks.Wait()
			requireBackgroundPairSteps(t, f.take(), tc.steps...)
			requireStartupPRLines(t, "start-up", logged, tc.logged...)
			requireStartupPRLines(t, "process log", standard, tc.standard...)
			if slept != 0 {
				t.Fatalf("a pass was tried again %d times", slept)
			}
			for _, id := range []string{"first", "second"} {
				if slices.Contains(tc.fixed, id) {
					f.requireFix(t, id, backgroundPairHead)
					continue
				}
				all := gateProofRead(t, f.raw, f.ctx, id)
				jobs, err := f.raw.ListJobs(f.ctx, id)
				if err != nil || all.Task.State != core.TaskApproved || all.Task.ApprovedHeadSHA != backgroundPairHead || len(all.Orders) != 0 || len(jobs) != 0 || len(all.Interventions) != 0 {
					t.Fatalf("%s kept a partial fix: task=%s orders=%s jobs=%+v err=%v", id, all.TaskText, all.OrdersText, jobs, err)
				}
				failures := all.payloads(t, "merge.conflict_dispatch_failed")
				if id == "first" && tc.create != nil {
					if len(failures) != 1 || failures[0]["next_retry_at"] != "2026-12-01T12:01:00Z" {
						t.Fatalf("dispatch failures=%v", failures)
					}
				} else if len(failures) != 0 || len(all.payloads(t, "merge.blocked")) != 0 {
					t.Fatalf("%s was not read, and its events are %+v", id, all.Events)
				}
			}
			f.requireSpies(t)
		})
	}
}

// seedActiveFix files an open conflict fix beside a task that stays approved.
func (f *backgroundPairFixture) seedActiveFix(t *testing.T, id string, claim bool) {
	t.Helper()
	job := core.Job{ID: id + "-implement-1", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
	if err := f.raw.CreateJob(f.ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(f.raw).CreateWorkOrder(f.ctx, core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, ReasonCode: "merge-conflict", BaselineSHA: backgroundPairHead}); err != nil {
		t.Fatal(err)
	}
	if !claim {
		return
	}
	if _, err := storetest.For(f.raw).ClaimWorkOrder(f.ctx, job.ID, core.WorkOrderClaim{SessionID: "fixer", ClientToken: "token", Lease: time.Hour}); err != nil {
		t.Fatal(err)
	}
}

// TestBackgroundPairActive: while a fix order is active, the locked background
// read answers UNKNOWN and the sweep adds nothing, even for a new head pair.
// Once that order ends, the same sweep starts the next fix.
func TestBackgroundPairActive(t *testing.T) {
	for _, claim := range []bool{false, true} {
		t.Run(fmt.Sprintf("claimed=%t", claim), func(t *testing.T) {
			f := newBackgroundPairFixture()
			task := f.seed(t, "active", backgroundPairOn)
			f.seedActiveFix(t, task.ID, claim)
			if current, err := f.raw.GetTask(f.ctx, task.ID); err != nil || current.State != core.TaskApproved {
				t.Fatalf("seeded task=%+v err=%v", current, err)
			}
			f.answer(task.ID, "CONFLICTING", "unseen-head")
			before := f.record(t, task.ID)
			var readiness MergeReadiness
			if err := f.d.withTaskSideEffectLock(f.ctx, task.ID, func(lockedCtx context.Context) error {
				var err error
				readiness, err = f.d.readMergeReadinessLocked(lockedCtx, task, readBySweep)
				return err
			}); err != nil || readiness.State != "UNKNOWN" || readiness.HeadSHA != "unseen-head" {
				t.Fatalf("readiness=%+v err=%v", readiness, err)
			}
			f.requireUnchanged(t, before, task.ID)
			f.sweep(t, 0)
			requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps(task.ID), backgroundPairReadSteps(task.ID)...)...)
			f.requireUnchanged(t, before, task.ID)

			orders, err := f.raw.ListTaskWorkOrders(f.ctx, task.ID)
			if err != nil || len(orders) != 1 {
				t.Fatalf("orders=%+v err=%v", orders, err)
			}
			var commands []core.WorkOrderCommand
			if claim {
				orders[0].State, commands = core.WorkOrderQueued, []core.WorkOrderCommand{core.WorkOrderCmdExpire}
			}
			orders[0].RetrySuppressed, orders[0].LastAttemptOutcome = true, core.WorkOrderOutcomeExpired
			if err = storetest.For(f.raw).UpdateWorkOrder(f.ctx, orders[0], commands...); err != nil {
				t.Fatal(err)
			}
			f.sweep(t, 1)
			requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(task.ID)...)
			if orders, err = f.raw.ListTaskWorkOrders(f.ctx, task.ID); err != nil || len(orders) != 2 {
				t.Fatalf("orders after the first fix ended=%+v err=%v", orders, err)
			}
			f.requireSpies(t)
		})
	}
}

// TestBackgroundPairLegacy: a gate-on approved task with no recorded approved
// commit is an old row. A background read starts and writes nothing on it, on
// any trigger and with an open conflict episode, while the task beside it that
// has the commit gets its fix. A person's read keeps binding the old row.
func TestBackgroundPairLegacy(t *testing.T) {
	for _, tc := range []struct{ name, reviewed, mergeable string }{
		{"reviewed commit only", backgroundPairHead, "CONFLICTING"},
		{"no commit", "", "CONFLICTING"},
		{"conflict ended", backgroundPairHead, "MERGEABLE"},
	} {
		for _, trigger := range backgroundPairTriggers() {
			t.Run(tc.name+"/"+trigger.name, func(t *testing.T) {
				f := newBackgroundPairFixture()
				unbound := f.seed(t, "unbound", backgroundPairOn, func(task *core.Task) { task.ApprovedHeadSHA, task.ReviewedHeadSHA = "", tc.reviewed })
				bound := f.seed(t, "bound", backgroundPairOn)
				if tc.mergeable == "MERGEABLE" {
					if err := f.raw.AppendEvent(f.ctx, core.Event{TaskID: unbound.ID, Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{"approved_head": tc.reviewed, "new_head": backgroundPairHead})}); err != nil {
						t.Fatal(err)
					}
				}
				f.answer(unbound.ID, tc.mergeable, backgroundPairHead)
				f.answer(bound.ID, "CONFLICTING", backgroundPairHead)
				before := f.record(t, unbound.ID)
				if err := trigger.run(f, unbound, bound); err != nil {
					t.Fatal(err)
				}
				requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps(unbound.ID), backgroundPairFixSteps(bound.ID)...)...)
				f.requireUnchanged(t, before, unbound.ID)
				f.requireFix(t, bound.ID, backgroundPairHead)
				f.requireSpies(t)
			})
		}
	}
}

// backgroundPairTrigger is one of the reads that no person asks for.
type backgroundPairTrigger struct {
	name string
	run  func(f *backgroundPairFixture, tasks ...core.Task) error
}

func backgroundPairTriggers() []backgroundPairTrigger {
	return []backgroundPairTrigger{
		{"sweep", func(f *backgroundPairFixture, _ ...core.Task) error {
			_, err := f.d.ReconcileMergeReadiness(f.ctx)
			return err
		}},
		{"check delivery", func(f *backgroundPairFixture, tasks ...core.Task) error {
			var branches []string
			for _, task := range tasks {
				branches = append(branches, task.Branch)
			}
			return f.d.ApplyChecksDelivery(f.ctx, "acme/app", "", branches)
		}},
		{"base push", func(f *backgroundPairFixture, _ ...core.Task) error {
			return f.d.ApplyBasePushDelivery(f.ctx, "acme/app", "refs/heads/main")
		}},
	}
}

// TestBackgroundPairLaterConflict: a background read ends a conflict episode
// when GitHub reports the pull request mergeable, at the approved head or a
// moved one, so a later conflict of the same head pair gets a fresh retry
// budget. An UNKNOWN answer ends nothing, and a mergeable answer with no open
// episode writes nothing.
func TestBackgroundPairLaterConflict(t *testing.T) {
	for _, tc := range []struct{ name, resolved string }{{"same head", backgroundPairHead}, {"moved head", movedHead}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			startupPRProcessLog(t, &lines{})
			task := f.seed(t, "later", backgroundPairOn)
			f.answer(task.ID, "MERGEABLE", tc.resolved)
			before := f.record(t, task.ID)
			f.sweep(t, 0)
			requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
			f.requireUnchanged(t, before, task.ID)

			refuse := true
			f.createErr = func(string) error {
				if refuse {
					return errors.New("order creation unavailable")
				}
				return nil
			}
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			for range 3 {
				f.sweep(t, 0)
				f.advance(time.Hour)
			}
			creates := 0
			for _, step := range f.take() {
				if step == "create "+task.ID {
					creates++
				}
			}
			if exhausted := gateProofCount(t, f.raw, f.ctx, task.ID, "merge.conflict_dispatch_exhausted"); creates != 3 || exhausted != 1 {
				t.Fatalf("creates=%d exhausted=%d, want 3 and 1", creates, exhausted)
			}
			refuse = false

			f.answer(task.ID, "UNKNOWN", backgroundPairHead)
			before = f.record(t, task.ID)
			f.sweep(t, 0)
			// GitHub gets two more asks while it still works on the answer.
			again := "read acme/app " + task.ID
			requireBackgroundPairSteps(t, f.take(), append(backgroundPairReadSteps(task.ID), again, again)...)
			f.requireUnchanged(t, before, task.ID)
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			f.sweep(t, 0)
			// The budget is still spent: the read happens and creates nothing.
			requireBackgroundPairSteps(t, f.take(), backgroundPairReadSteps(task.ID)...)
			f.requireUnchanged(t, before, task.ID)

			f.answer(task.ID, "MERGEABLE", tc.resolved)
			f.sweep(t, 0)
			if steps, want := f.take(), append(backgroundPairReadSteps(task.ID), "merge.conflict_cleared "+task.ID); !slices.Equal(steps, want) {
				t.Errorf("steps=%v, want %v", steps, want)
			}
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			f.sweep(t, 1)
			requireBackgroundPairSteps(t, f.take(), backgroundPairFixSteps(task.ID)...)
			all := gateProofRead(t, f.raw, f.ctx, task.ID)
			if len(all.payloads(t, "merge.blocked")) != 2 || len(all.payloads(t, "merge.conflict_cleared")) != 1 || len(all.Orders) != 1 || all.Task.ApprovedHeadSHA != backgroundPairHead {
				t.Fatalf("task=%s orders=%s events=%+v", all.TaskText, all.OrdersText, all.Events)
			}
			f.requireSpies(t)
		})
	}
}

// TestBackgroundPairRelist: the sweep lists a task, and the task changes
// before the sweep has its lock. The task read under the lock decides alone.
func TestBackgroundPairRelist(t *testing.T) {
	perform := func(t *testing.T, f *backgroundPairFixture, id string, commands ...taskops.Command) {
		t.Helper()
		for _, command := range commands {
			command.ProjectStages = true
			if _, err := taskops.New(f.raw).Perform(f.ctx, id, command); err != nil {
				t.Fatal(err)
			}
		}
	}
	toGate := []taskops.Command{{Kind: core.TaskRefreshReview, NextStage: core.StageReview}, {Kind: core.TaskDispatchStart, NextStage: core.StageReview}, {Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement}}
	for _, tc := range []struct {
		name   string
		gate   backgroundPairGate
		atGate bool
		change func(*testing.T, *backgroundPairFixture, string)
		state  core.TaskState
		fix    bool
	}{
		{name: "unchanged", gate: backgroundPairOn, fix: true},
		{name: "closed", gate: backgroundPairOn, state: core.TaskClosed, change: func(t *testing.T, f *backgroundPairFixture, id string) {
			perform(t, f, id, taskops.Command{Kind: core.TaskCancel})
		}},
		{name: "moved to the merge gate", gate: backgroundPairOn, state: core.TaskAwaiting, change: func(t *testing.T, f *backgroundPairFixture, id string) {
			perform(t, f, id, toGate...)
		}},
		{name: "fix started by a person", gate: backgroundPairOn, state: core.TaskQueued, change: func(t *testing.T, f *backgroundPairFixture, id string) {
			if readiness, err := f.d.ReadMergeReadiness(f.ctx, core.Task{ID: id}); err != nil || readiness.State != "CONFLICTING" {
				t.Fatalf("readiness=%+v err=%v", readiness, err)
			}
		}},
		{name: "fix already open", gate: backgroundPairOn, state: core.TaskApproved, change: func(t *testing.T, f *backgroundPairFixture, id string) {
			f.seedActiveFix(t, id, false)
		}},
		{name: "listed at the gate, approved with the gate off", gate: backgroundPairOff, atGate: true, state: core.TaskApproved, change: func(t *testing.T, f *backgroundPairFixture, id string) {
			perform(t, f, id, taskops.Command{Kind: core.TaskInterventionApproveReview})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			task := f.seed(t, "relist", tc.gate)
			if tc.atGate {
				perform(t, f, task.ID, toGate...)
			}
			f.answer(task.ID, "CONFLICTING", backgroundPairHead)
			var changed string
			f.beforeLock = func(id string) {
				f.beforeLock = nil
				if tc.change != nil {
					tc.change(t, f, id)
				}
				changed = f.record(t, id)
				f.take()
				f.step("changed %s", id)
			}
			if tc.fix {
				f.sweep(t, 1)
				requireBackgroundPairSteps(t, f.take(), append([]string{"changed relist"}, backgroundPairFixSteps(task.ID)[1:]...)...)
				f.requireFix(t, task.ID, backgroundPairHead)
				f.requireSpies(t)
				return
			}
			if _, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil {
				t.Fatal(err)
			}
			requireBackgroundPairSteps(t, f.take(), "changed relist", "lock relist", "read acme/app relist")
			f.requireUnchanged(t, changed, task.ID)
			if current, err := f.raw.GetTask(f.ctx, task.ID); err != nil || current.State != tc.state {
				t.Fatalf("task=%+v err=%v, want %s", current, err, tc.state)
			}
			f.requireSpies(t)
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
