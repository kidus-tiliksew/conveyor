package store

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
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func eventAttemptID(t *testing.T, events []core.Event, kind, jobID string) string {
	t.Helper()
	for _, event := range events {
		if event.Kind != kind || event.JobID != jobID {
			continue
		}
		var payload struct {
			AttemptID string `json:"attempt_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("decode %s payload: %v", kind, err)
		}
		return payload.AttemptID
	}
	t.Fatalf("%s event for job %s not found", kind, jobID)
	return ""
}

func eventAttemptIDs(t *testing.T, events []core.Event, kind, jobID string) []string {
	t.Helper()
	var ids []string
	for _, event := range events {
		if event.Kind != kind || event.JobID != jobID {
			continue
		}
		var payload struct {
			AttemptID string `json:"attempt_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("decode %s payload: %v", kind, err)
		}
		ids = append(ids, payload.AttemptID)
	}
	return ids
}

func TestTaskAssigneeConstrainsClaimsAndClearRestoresEligibility(t *testing.T) {
	ctx := WithActor(WithWorkspace(t.Context(), "demo"), Actor{ID: UserActorID("operator"), Role: core.ActorUser})
	st := NewMemory()
	now := time.Now().UTC()
	create := func(id string) core.WorkOrder {
		task := core.Task{ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskRunning, CreatedAt: now}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: id + "-implement", TaskID: id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: id + "-implement", TaskID: id, JobID: id + "-implement", Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
		if err := storetestFor(st).CreateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
		return order
	}
	assigned := create("assigned")
	if err := SetMemoryWorkspaceMember(st, "demo", "usr-alice", true); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, assigned.TaskID, "usr-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, assigned.ID, core.WorkOrderClaim{SessionID: "bob", ClientToken: "bob", OwnerUserID: "usr-bob"}); err == nil || !strings.Contains(err.Error(), "usr-alice") {
		t.Fatalf("non-assignee claim error = %v", err)
	}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, assigned.ID, core.WorkOrderClaim{SessionID: "alice", ClientToken: "alice", OwnerUserID: "usr-alice"}); err != nil {
		t.Fatalf("assignee claim: %v", err)
	}

	cleared := create("cleared")
	if _, err := taskops.New(st).SetAssignee(ctx, cleared.TaskID, "usr-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, cleared.TaskID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, cleared.ID, core.WorkOrderClaim{SessionID: "first-come", ClientToken: "first-come", OwnerUserID: "usr-bob"}); err != nil {
		t.Fatalf("claim after clear: %v", err)
	}

	events, err := st.ListEvents(ctx, assigned.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	var assignmentEvents int
	for _, event := range events {
		if event.Kind == "task.assignee.set" {
			assignmentEvents++
			if event.ActorID != UserActorID("operator") || event.ActorRole != core.ActorUser {
				t.Fatalf("assignment actor = %s/%s", event.ActorID, event.ActorRole)
			}
		}
	}
	if assignmentEvents != 1 {
		t.Fatalf("assignment events = %d, want 1", assignmentEvents)
	}
}

func TestMemoryAttemptIdentityIsFreshAcrossSameSessionReclaims(t *testing.T) {
	ctx := WithWorkspace(WithActor(context.Background(), SystemActor()), "demo")
	st := NewMemory()
	task := core.Task{ID: "attempt-identity-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: "attempt-identity-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claim := core.WorkOrderClaim{SessionID: "warm-session", ClientToken: "warm-token", ClaimantID: "worker", Lease: time.Minute}
	first, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, claim)
	if err != nil || first.AttemptID == "" {
		t.Fatalf("first claim=%+v err=%v", first, err)
	}
	firstClosed, err := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{SessionID: claim.SessionID, Outcome: core.WorkOrderOutcomeCancelled})
	if err != nil || firstClosed.LastAttemptID != first.AttemptID {
		t.Fatalf("first close=%+v err=%v", firstClosed, err)
	}
	if _, err = storetestFor(st).RecoverWorkOrder(ctx, job.ID, "same-session-reclaim", time.Hour); err != nil {
		t.Fatal(err)
	}
	second, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, claim)
	if err != nil || second.AttemptID == "" || second.AttemptID == first.AttemptID {
		t.Fatalf("second claim=%+v first_attempt=%q err=%v", second, first.AttemptID, err)
	}
	secondClosed, err := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{SessionID: claim.SessionID, Outcome: core.WorkOrderOutcomeCancelled})
	if err != nil || secondClosed.LastAttemptID != second.AttemptID {
		t.Fatalf("second close=%+v err=%v", secondClosed, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	claimIDs := eventAttemptIDs(t, events, "work_order.claimed", job.ID)
	closeIDs := eventAttemptIDs(t, events, "work_order.released", job.ID)
	if len(claimIDs) != 2 || len(closeIDs) != 2 || claimIDs[0] != first.AttemptID || claimIDs[1] != second.AttemptID || closeIDs[0] != first.AttemptID || closeIDs[1] != second.AttemptID {
		t.Fatalf("attempt event groups claims=%v closes=%v", claimIDs, closeIDs)
	}
}

func TestMemoryCheckpointContextCandidatesRequireOpenPausedUnattachedTask(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	now := time.Now().UTC()
	seed := func(id, reason string) {
		t.Helper()
		task := core.Task{ID: id, Workspace: "demo", Title: id, State: core.TaskRunning, CreatedAt: now}
		job := core.Job{ID: id + "-job", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{
			ID: job.ID, TaskID: id, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
			LastAttemptOutcome: core.WorkOrderOutcomeReleased, LastFailureMessage: reason,
			QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("eligible", core.WorkOrderReleaseReasonOperatorCheckpointReached)
	seed("other-release", "worker stopped")
	seed("attached", core.WorkOrderReleaseReasonOperatorCheckpointReached)
	if err := st.AppendEvent(ctx, core.Event{TaskID: "attached", Kind: TaskContextRequirementAdded,
		Payload: core.JSONPayload(map[string]any{"id": "req-confirmed"}), At: now}); err != nil {
		t.Fatal(err)
	}

	got, err := st.ListCheckpointContextCandidates(ctx, "req-confirmed")
	if err != nil || len(got) != 1 || got[0].ID != "eligible" {
		t.Fatalf("candidates=%+v err=%v", got, err)
	}
}

func TestMemoryReviewRequirementSnapshotSurvivesReload(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	now := time.Now().UTC()
	task := core.Task{ID: "snapshot-memory", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: now}
	job := core.Job{ID: task.ID + "-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	snapshot := []core.ServedRequirementContext{{ID: "req-memory", Version: 2, Statements: []core.RequirementStatement{{ID: "REQ-1"}}}}
	governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: "DESIGN-memory", Version: 3}}, Decisions: []core.Decision{}}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "snapshot-session", ClientToken: "secret", Lease: time.Minute, Requirements: snapshot, Governance: governance}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := st.GetWorkOrder(ctx, job.ID)
	if err != nil || len(reloaded.ServedRequirementSnapshot) != 1 || reloaded.ServedRequirementSnapshot[0].Version != 2 {
		t.Fatalf("reloaded=%+v err=%v", reloaded.ServedRequirementSnapshot, err)
	}
	if reloaded.GovernanceSnapshot == nil || len(reloaded.GovernanceSnapshot.Designs) != 1 || reloaded.GovernanceSnapshot.Designs[0].Version != 3 {
		t.Fatalf("reloaded governance=%+v", reloaded.GovernanceSnapshot)
	}
}

func TestMemoryCreateWorkOrderRejectsExplicitNonCreateStates(t *testing.T) {
	t.Parallel()
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	task := core.Task{ID: "create-order-state", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: task.ID + "-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	for _, state := range []core.WorkOrderState{core.WorkOrderCompleted, core.WorkOrderCancelled, core.WorkOrderStale, "unsupported"} {
		id := job.ID + "-" + string(state)
		err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, State: state})
		var transitionErr *core.ErrInvalidTransition
		if !errors.As(err, &transitionErr) || transitionErr.Space != core.WorkOrderLifecycle || transitionErr.From != "" || transitionErr.Command != string(core.WorkOrderCmdCreate) {
			t.Fatalf("state %q error = %v", state, err)
		}
		if _, getErr := st.GetWorkOrder(ctx, id); getErr == nil {
			t.Fatalf("state %q was persisted", state)
		}
	}
}

func TestMemoryReviewRequeueRecordsStageAdvance(t *testing.T) {
	t.Parallel()
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	task := core.Task{ID: "review-requeue-command", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, ReviewRound: 1, ReviewSeat: 1}); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: task.ID, JobID: job.ID, ReviewWorkOrderID: job.ID, ReviewRound: 1, ReviewSeat: 1, Verdict: "changes_requested", ReasonCode: "tests", Summary: "revise", Feedback: "fix it", MaxBounces: 3, Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "fix it", RequestedFix: "fix"}}}); err != nil {
		t.Fatal(err)
	}
	persisted, err := st.GetTask(ctx, task.ID)
	if err != nil || persisted.State != core.TaskQueued || persisted.NextStage != core.StageImplement {
		t.Fatalf("task=%+v err=%v", persisted, err)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "task.state_changed" && strings.Contains(string(event.Payload), `"command":"stage.advance"`) {
			return
		}
	}
	t.Fatal("review requeue did not record stage.advance")
}

func TestReviewVerdictDiagnosticsDistinguishClaimedExpiredAndReleased(t *testing.T) {
	now := time.Now().UTC()
	claimed := core.WorkOrder{
		ID: "review-claimed", JobID: "job-claimed", Stage: core.StageReview, State: core.WorkOrderClaimed,
		ReviewRound: 2, ReviewSeat: 1, ExecutionStartedAt: now.Add(-time.Minute), LeaseExpiresAt: now.Add(time.Minute),
	}
	expiredClaim := core.WorkOrder{
		ID: "review-expired", JobID: "job-expired", Stage: core.StageReview, State: core.WorkOrderClaimed,
		ReviewRound: 2, ReviewSeat: 2, LeaseExpiresAt: now.Add(-time.Minute),
	}
	expired := expiredClaim
	expired.State, expired.LeaseExpiresAt = core.WorkOrderQueued, time.Time{}
	releasedClaim := core.WorkOrder{
		ID: "review-released", JobID: "job-released", Stage: core.StageReview, State: core.WorkOrderClaimed,
		ReviewRound: 2, ReviewSeat: 3, LeaseExpiresAt: now.Add(-time.Minute),
	}
	released := releasedClaim
	released.State, released.LeaseExpiresAt = core.WorkOrderQueued, time.Time{}
	terminalClaim := core.WorkOrder{
		ID: "review-terminal", JobID: "job-terminal", Stage: core.StageReview, State: core.WorkOrderClaimed,
		ReviewRound: 2, ReviewSeat: 4, LeaseExpiresAt: now.Add(-time.Minute),
	}
	terminal := terminalClaim
	terminal.State, terminal.LeaseExpiresAt = core.WorkOrderQueued, time.Time{}
	events := []core.Event{
		{JobID: expired.JobID, Kind: "work_order.claimed", Payload: core.JSONPayload(expiredClaim), At: now.Add(-2 * time.Minute)},
		{JobID: released.JobID, Kind: "work_order.claimed", Payload: core.JSONPayload(releasedClaim), At: now.Add(-2 * time.Minute)},
		{JobID: released.JobID, Kind: "work_order.released", Payload: core.JSONPayload(map[string]string{"reason": "harness exited without terminal verdict submission"}), At: now.Add(-30 * time.Second)},
		{JobID: terminal.JobID, Kind: "work_order.claimed", Payload: core.JSONPayload(terminalClaim), At: now.Add(-2 * time.Minute)},
		{JobID: terminal.JobID, Kind: "review.completed", Payload: core.JSONPayload(map[string]string{"review_work_order_id": terminal.ID}), At: now.Add(-30 * time.Second)},
	}
	diagnostics := ReviewVerdictDiagnostics([]core.WorkOrder{claimed, expired, released, terminal}, events, now)
	if len(diagnostics) != 2 {
		t.Fatalf("diagnostics=%+v", diagnostics)
	}
	if diagnostics[0].WorkOrderID != expired.ID || diagnostics[0].Status != ReviewExpiredWithoutVerdict || diagnostics[0].ReviewSeat != 2 {
		t.Fatalf("expired diagnostic=%+v", diagnostics[0])
	}
	if diagnostics[1].WorkOrderID != claimed.ID || diagnostics[1].Status != ReviewClaimedWithoutVerdict || diagnostics[1].ReviewSeat != 1 {
		t.Fatalf("claimed diagnostic=%+v", diagnostics[1])
	}
}

func TestMemoryWorkOrderRejectsSelfReview(t *testing.T) {
	t.Parallel()
	ctx := WithActor(context.Background(), SystemActor())
	st := NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "task", State: core.TaskRunning, NextStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	for _, job := range []core.Job{{ID: "implement", TaskID: "task", Stage: core.StageImplement}, {ID: "review", TaskID: "task", Stage: core.StageReview}} {
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	for _, order := range []core.WorkOrder{{ID: "implement", TaskID: "task", JobID: "implement", Stage: core.StageImplement, State: core.WorkOrderQueued}, {ID: "review", TaskID: "task", JobID: "review", Stage: core.StageReview, State: core.WorkOrderQueued}} {
		if err := storetestFor(st).CreateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
	}
	claim := core.WorkOrderClaim{SessionID: "session-a", ClientToken: "token-a", Agent: "codex", Model: "gpt"}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, "implement", claim); err != nil {
		t.Fatal(err)
	}
	if _, err := storetestFor(st).ClaimWorkOrder(ctx, "review", claim); err == nil || RefusalCode(err) != RefusalReviewNotIndependent || !strings.Contains(RefusalCauseText(err), "self-review forbidden") {
		t.Fatalf("self review error=%v", err)
	}
	claim.SessionID = "session-b"
	claim.ClientToken = "token-b"
	review, err := storetestFor(st).ClaimWorkOrder(ctx, "review", claim)
	if err != nil {
		t.Fatalf("fresh review claim: %v", err)
	}
	if review.ModelEnforcement != "self-reported" {
		t.Fatalf("manual review enforcement=%q", review.ModelEnforcement)
	}
}

func TestMemoryWorkOrderRequiresLinkedTaskJobAndWorkspace(t *testing.T) {
	t.Parallel()
	st := NewMemory()
	ctxA := WithWorkspace(WithActor(context.Background(), SystemActor()), "alpha")
	ctxB := WithWorkspace(WithActor(context.Background(), SystemActor()), "beta")
	for _, task := range []core.Task{{ID: "task-a", Workspace: "alpha"}, {ID: "task-b", Workspace: "beta"}} {
		ctx := ctxA
		if task.Workspace == "beta" {
			ctx = ctxB
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: "job-" + task.Workspace, TaskID: task.ID, Stage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
	}
	if err := storetestFor(st).CreateWorkOrder(ctxB, core.WorkOrder{ID: "wrong-workspace", TaskID: "task-a", JobID: "job-alpha", Stage: core.StageImplement}); err == nil {
		t.Fatal("cross-workspace work order succeeded")
	}
	if err := storetestFor(st).CreateWorkOrder(ctxA, core.WorkOrder{ID: "wrong-task", TaskID: "task-a", JobID: "job-beta", Stage: core.StageImplement}); err == nil {
		t.Fatal("work order linked a task to another task's job")
	}
	if err := storetestFor(st).CreateWorkOrder(ctxA, core.WorkOrder{ID: "wrong-stage", TaskID: "task-a", JobID: "job-alpha", Stage: core.StageReview}); err == nil {
		t.Fatal("work order linked a job at the wrong stage")
	}
	if err := storetestFor(st).CreateWorkOrder(ctxA, core.WorkOrder{ID: "valid", TaskID: "task-a", JobID: "job-alpha", Stage: core.StageImplement}); err != nil {
		t.Fatalf("valid work order: %v", err)
	}
}

func TestMemoryTimedOutWorkOrderRejectsStaleUpdate(t *testing.T) {
	t.Parallel()
	ctx := WithActor(context.Background(), SystemActor())
	st := NewMemory()
	task := core.Task{ID: "timeout-task", State: core.TaskRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "timeout-job", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage}); err != nil {
		t.Fatal(err)
	}
	stale, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		SessionID: "session", ClientToken: "token", Lease: time.Minute, ExecutionTimeout: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	attemptID := stale.AttemptID
	expired := stale
	deadline := time.Now().Add(-time.Second)
	expired.ExecutionDeadline = deadline
	if err = storetestFor(st).UpdateWorkOrder(ctx, expired); err != nil {
		t.Fatal(err)
	}
	if _, err = st.GetWorkOrder(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	stale.State = core.WorkOrderSubmitted
	if err = storetestFor(st).UpdateWorkOrder(ctx, stale); !errors.Is(err, ErrWorkOrderTimedOut) {
		t.Fatalf("stale update error = %v", err)
	}
	current, err := st.GetWorkOrder(ctx, job.ID)
	if err != nil || current.State != core.WorkOrderTimedOut {
		t.Fatalf("current = %+v, err = %v", current, err)
	}
	if attemptID == "" || current.AttemptID != "" || current.LastAttemptID != attemptID || current.SessionID != "" {
		t.Fatalf("timed-out attempt identity current=%+v want last_attempt_id=%q", current, attemptID)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil || eventAttemptID(t, events, "work_order.timed_out", job.ID) != attemptID {
		t.Fatalf("timed-out event identity err=%v want=%q", err, attemptID)
	}
	jobs, err := st.ListJobs(ctx, task.ID)
	if err != nil || len(jobs) != 1 || !jobs[0].EndedAt.Equal(deadline) {
		t.Fatalf("timeout job=%+v err=%v want ended_at=%s", jobs, err, deadline)
	}
}

func TestMemoryCreateSpecVersionAlwaysStartsUnapproved(t *testing.T) {
	t.Parallel()
	ctx := WithActor(context.Background(), SystemActor())
	st := NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "spec-task", State: core.TaskAwaiting}); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: "spec-task", Content: "# Spec", Approved: true, ApprovedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.Approved || !created.ApprovedAt.IsZero() {
		t.Fatalf("created spec bypassed approval gate: %+v", created)
	}
}

func TestMemoryWorkerFailureBackoffSuppressionAndRecovery(t *testing.T) {
	ctx := WithWorkspace(WithActor(context.Background(), Actor{ID: "operator", Role: core.ActorHuman}), "demo")
	st := NewMemory()
	task := core.Task{ID: "retry-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: "retry-job", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	workerID := "worker-1"
	policy := core.WorkOrderRelease{Outcome: core.WorkOrderOutcomeChildFailure, Reason: "harness exited: status 1", FailureCategory: core.WorkOrderFailureProviderUsageLimit, InitialRetryDelay: time.Second, MaximumRetryDelay: 4 * time.Second, AutomaticRetryLimit: 3}
	wantDelays := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	var priorStart time.Time
	for attempt := 0; attempt < 4; attempt++ {
		sessionID := fmt.Sprintf("session-%d", attempt)
		claimed, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: sessionID, ClientToken: fmt.Sprintf("token-%d", attempt), ClaimantID: workerID, Lease: time.Minute, ExecutionTimeout: time.Hour})
		if err != nil {
			t.Fatalf("claim %d: %v", attempt, err)
		}
		if claimed.AttemptID == "" {
			t.Fatalf("claim %d has empty attempt id", attempt)
		}
		if !priorStart.IsZero() && !claimed.ExecutionStartedAt.After(priorStart) {
			t.Fatalf("attempt %d reused execution start %v", attempt, claimed.ExecutionStartedAt)
		}
		priorStart = claimed.ExecutionStartedAt
		if attempt == 1 {
			if _, staleErr := storetestFor(st).RenewWorkerClaim(ctx, job.ID, workerID, "session-0", time.Minute); !errors.Is(staleErr, ErrWorkOrderClaimLost) {
				t.Fatalf("stale renew error=%v", staleErr)
			}
			if _, staleErr := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, workerID, core.WorkOrderRelease{SessionID: "session-0", Outcome: core.WorkOrderOutcomeCancelled}); !errors.Is(staleErr, ErrWorkOrderClaimLost) {
				t.Fatalf("stale release error=%v", staleErr)
			}
		}
		exit := 1
		policy.SessionID = sessionID
		policy.ExitStatus = &exit
		released, err := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, workerID, policy)
		if err != nil {
			t.Fatalf("release %d: %v", attempt, err)
		}
		if released.WorkerID != "" || !released.ExecutionStartedAt.IsZero() || !released.ExecutionDeadline.IsZero() {
			t.Fatalf("release %d retained active attempt: %+v", attempt, released)
		}
		if released.AttemptID != "" || released.LastAttemptID != claimed.AttemptID || released.LastFailureCategory != core.WorkOrderFailureProviderUsageLimit {
			t.Fatalf("release %d attempt projection: %+v", attempt, released)
		}
		if attempt < len(wantDelays) {
			if released.RetrySuppressed || released.AutomaticRetryCount != attempt+1 || released.NextRetryAt.Sub(released.LastFailureAt) != wantDelays[attempt] {
				t.Fatalf("release %d retry state: %+v", attempt, released)
			}
			if _, claimErr := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "too-soon", ClientToken: "too-soon"}); claimErr == nil || RefusalCode(claimErr) != RefusalRetryBackoff || !strings.Contains(RefusalCauseText(claimErr), "backoff") {
				t.Fatalf("release %d immediate claim error=%v", attempt, claimErr)
			}
			released.NextRetryAt = time.Now().Add(-time.Millisecond)
			if err = storetestFor(st).UpdateWorkOrder(ctx, released); err != nil {
				t.Fatal(err)
			}
		} else if !released.RetrySuppressed || !released.NextRetryAt.IsZero() || released.AutomaticRetryCount != 3 {
			t.Fatalf("final suppression: %+v", released)
		}
	}
	if _, err := storetestFor(st).RecoverWorkOrder(WithWorkspace(ctx, "other"), job.ID, "recover-1", time.Hour); err == nil {
		t.Fatal("cross-workspace recovery succeeded")
	}
	recovered, err := storetestFor(st).RecoverWorkOrder(ctx, job.ID, "recover-1", time.Hour)
	if err != nil || !recovered.Claimable || recovered.RetrySuppressed || recovered.AutomaticRetryCount != 0 {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
	duplicate, err := storetestFor(st).RecoverWorkOrder(ctx, job.ID, "recover-1", time.Hour)
	if err != nil || duplicate.RedispatchCount != recovered.RedispatchCount {
		t.Fatalf("duplicate=%+v err=%v", duplicate, err)
	}
	events, _ := st.CountEvents(ctx, task.ID, "work_order.redispatched")
	if events != 1 {
		t.Fatalf("redispatch events=%d", events)
	}
}

func TestMemoryTransientConnectivityBackoffResetAndObservability(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), Actor{ID: "operator", Role: core.ActorHuman}), "demo")
	st := NewMemory()
	task := core.Task{ID: "connectivity-retry-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: "connectivity-retry-job", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}

	workerID := "connectivity-worker"
	release := func(attempt int, category string, progress bool) core.WorkOrder {
		t.Helper()
		sessionID := fmt.Sprintf("connectivity-session-%d", attempt)
		_, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: sessionID, ClientToken: sessionID, Lease: time.Minute, ExecutionTimeout: time.Hour})
		if err != nil {
			t.Fatalf("claim %d: %v", attempt, err)
		}
		if progress {
			if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, JobID: job.ID, Kind: "work_order.progress_reported", Payload: core.JSONPayload(map[string]any{"message": "made progress"}), At: time.Now().UTC()}); err != nil {
				t.Fatalf("progress %d: %v", attempt, err)
			}
		}
		result, err := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, workerID, core.WorkOrderRelease{
			SessionID: sessionID, Outcome: core.WorkOrderOutcomeChildFailure, Reason: "harness exited",
			FailureCategory: category, FailureDetail: fmt.Sprintf("failure-%d", attempt), AutomaticRetryLimit: 10,
			InitialRetryDelay: time.Second, MaximumRetryDelay: 4 * time.Second,
		})
		if err != nil {
			t.Fatalf("release %d: %v", attempt, err)
		}
		return result
	}
	advance := func(order core.WorkOrder) {
		t.Helper()
		order.NextRetryAt = time.Now().Add(-time.Millisecond)
		if err := storetestFor(st).UpdateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
	}

	for index, want := range []time.Duration{30 * time.Second, 2 * time.Minute, 8 * time.Minute, 8 * time.Minute} {
		result := release(index+1, core.WorkOrderFailureTransientConnectivity, false)
		if got := result.NextRetryAt.Sub(result.LastFailureAt); got != want {
			t.Fatalf("transient attempt %d delay=%s want=%s", index+1, got, want)
		}
		wantCount := index + 1
		if !strings.Contains(result.LastFailureDetail, fmt.Sprintf("consecutive_transient_failures=%d", wantCount)) || !strings.Contains(result.LastFailureDetail, "next_attempt_at=") {
			t.Fatalf("transient attempt %d detail=%q", index+1, result.LastFailureDetail)
		}
		advance(result)
	}

	nonTransient := release(5, "contract_violation", false)
	if got := nonTransient.NextRetryAt.Sub(nonTransient.LastFailureAt); got != 4*time.Second {
		t.Fatalf("non-transient delay=%s want=%s", got, 4*time.Second)
	}
	advance(nonTransient)
	afterCategoryBreak := release(6, core.WorkOrderFailureTransientConnectivity, false)
	if got := afterCategoryBreak.NextRetryAt.Sub(afterCategoryBreak.LastFailureAt); got != 30*time.Second {
		t.Fatalf("category-break delay=%s want=30s", got)
	}
	advance(afterCategoryBreak)
	afterProgress := release(7, core.WorkOrderFailureTransientConnectivity, true)
	if got := afterProgress.NextRetryAt.Sub(afterProgress.LastFailureAt); got != 30*time.Second {
		t.Fatalf("progress-reset delay=%s want=30s", got)
	}
	advance(afterProgress)
	var exhausted core.WorkOrder
	for attempt := 8; attempt <= 11; attempt++ {
		exhausted = release(attempt, core.WorkOrderFailureTransientConnectivity, false)
		if attempt < 11 {
			advance(exhausted)
		}
	}
	if !exhausted.RetrySuppressed || exhausted.AutomaticRetryCount != 10 || !exhausted.NextRetryAt.IsZero() || !strings.Contains(exhausted.LastFailureDetail, "next_attempt_at=none") {
		t.Fatalf("transient exhaustion=%+v", exhausted)
	}
	if _, err := storetestFor(st).RecoverWorkOrder(ctx, job.ID, "transient-recovery", time.Hour); err != nil {
		t.Fatal(err)
	}

	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	var redispatchPayload map[string]any
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Kind {
		case "work_order.redispatched":
			if redispatchPayload == nil {
				if err = json.Unmarshal(events[i].Payload, &redispatchPayload); err != nil {
					t.Fatal(err)
				}
			}
		case "work_order.child_failed":
			if payload != nil {
				continue
			}
			if err = json.Unmarshal(events[i].Payload, &payload); err != nil {
				t.Fatal(err)
			}
		}
	}
	if payload["failure_category"] != core.WorkOrderFailureTransientConnectivity || payload["consecutive_transient_failures"] != float64(5) || payload["next_retry_at"] == nil {
		t.Fatalf("failure payload=%v", payload)
	}
	if redispatchPayload["failure_category"] != core.WorkOrderFailureTransientConnectivity || redispatchPayload["consecutive_transient_failures"] != float64(5) || redispatchPayload["next_retry_at"] == nil {
		t.Fatalf("redispatch payload=%v", redispatchPayload)
	}
}

func TestMemoryStalledOutcomeConsumesRetryAndReachesNeedsOperator(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	task := core.Task{ID: "stalled-retry-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: "stalled-retry-job", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	var released core.WorkOrder
	for attempt := 0; attempt < 4; attempt++ {
		session := fmt.Sprintf("stall-session-%d", attempt)
		if _, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Minute}); err != nil {
			t.Fatalf("claim %d: %v", attempt, err)
		}
		var err error
		released, err = storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{
			SessionID: session, Outcome: core.WorkOrderOutcomeStalled, Reason: "no child output",
			AutomaticRetryLimit: 3, InitialRetryDelay: time.Millisecond, MaximumRetryDelay: 4 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("release %d: %v", attempt, err)
		}
		if attempt < 3 {
			if released.RetrySuppressed || released.AutomaticRetryCount != attempt+1 {
				t.Fatalf("retry %d state=%+v", attempt, released)
			}
			released.NextRetryAt = time.Now().Add(-time.Millisecond)
			if err = storetestFor(st).UpdateWorkOrder(ctx, released); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !released.RetrySuppressed || released.LastAttemptOutcome != core.WorkOrderOutcomeStalled || released.AutomaticRetryCount != 3 {
		t.Fatalf("stalled exhaustion=%+v", released)
	}
	if stalled := StalledTask([]core.WorkOrder{released}); stalled == nil || !strings.Contains(stalled.Reason, "retry") {
		t.Fatalf("needs-operator projection=%+v", stalled)
	}
	if events, err := st.CountEvents(ctx, task.ID, "work_order.stalled"); err != nil || events != 4 {
		t.Fatalf("stalled events=%d err=%v", events, err)
	}
}

func TestMemoryFirstActivityTimeoutUsesExistingRetryAuditAndStallEvidence(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	now := time.Now().UTC()
	task := core.Task{ID: "first-activity-timeout-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: now}
	job := core.Job{ID: "first-activity-timeout-order", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	const reason = "harness produced no output before first_activity_timeout"
	var released core.WorkOrder
	for attempt := 1; attempt <= 2; attempt++ {
		session := fmt.Sprintf("first-activity-timeout-%d", attempt)
		if _, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Minute, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
		var err error
		released, err = storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{
			SessionID: session, Outcome: core.WorkOrderOutcomeChildFailure, Reason: reason,
			AutomaticRetryLimit: 1, InitialRetryDelay: time.Millisecond, MaximumRetryDelay: time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if released.RetrySuppressed || released.NextRetryAt.IsZero() {
				t.Fatalf("first timeout did not enter bounded retry: %+v", released)
			}
			released.NextRetryAt = now.Add(-time.Second)
			if err = storetestFor(st).UpdateWorkOrder(ctx, released); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !released.RetrySuppressed || released.LastFailureMessage != reason || released.State != core.WorkOrderQueued {
		t.Fatalf("suppressed timeout=%+v", released)
	}
	stalled := StalledTask([]core.WorkOrder{released})
	if stalled == nil || stalled.LastFailure != reason || stalled.WorkOrder.ID != released.ID {
		t.Fatalf("stalled evidence=%+v", stalled)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	childFailures := 0
	for _, event := range events {
		if event.Kind != "work_order.child_failed" {
			continue
		}
		childFailures++
		if !strings.Contains(string(event.Payload), reason) {
			t.Fatalf("timeout event omitted stable reason: %s", event.Payload)
		}
	}
	if childFailures != 2 || !strings.Contains(string(events[len(events)-1].Payload), `"retry_suppressed":true`) {
		t.Fatalf("child failure events=%d final=%s", childFailures, events[len(events)-1].Payload)
	}
}

func TestMemorySuppressesSecondIdenticalNonEmptyChildFailure(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "demo")
	st := NewMemory()
	now := time.Now().UTC()
	task := core.Task{ID: "identical-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: now}
	job := core.Job{ID: "identical-order", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		session := fmt.Sprintf("identical-%d", attempt)
		if _, err := storetestFor(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Minute, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
		released, err := storetestFor(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{SessionID: session, Outcome: core.WorkOrderOutcomeChildFailure, Reason: "exit status 1", FailureDetail: "  provider rejected model  ", AutomaticRetryLimit: 3, InitialRetryDelay: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 1 {
			if released.RetrySuppressed || released.LastFailureDetail != "provider rejected model" {
				t.Fatalf("first failure=%+v", released)
			}
			released.NextRetryAt = now.Add(-time.Second)
			if err = storetestFor(st).UpdateWorkOrder(ctx, released); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if !released.RetrySuppressed || !released.NextRetryAt.IsZero() || released.AutomaticRetryCount != 2 || released.RetrySuppressionReason != core.IdenticalFailureSuppressionReason {
			t.Fatalf("second failure=%+v", released)
		}
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if payload := string(events[len(events)-1].Payload); !strings.Contains(payload, `"detail":"provider rejected model"`) || !strings.Contains(payload, core.IdenticalFailureSuppressionReason) {
		t.Fatalf("event payload=%s", payload)
	}

	differentJob := core.Job{ID: "different-order", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err = st.CreateJob(ctx, differentJob); err != nil {
		t.Fatal(err)
	}
	if err = storetestFor(st).CreateWorkOrder(ctx, core.WorkOrder{ID: differentJob.ID, TaskID: task.ID, JobID: differentJob.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	for attempt, detail := range []string{"first output", "different output"} {
		session := fmt.Sprintf("different-%d", attempt)
		if _, err = storetestFor(st).ClaimWorkOrder(ctx, differentJob.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Minute, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
		var released core.WorkOrder
		released, err = storetestFor(st).ReleaseWorkerClaim(ctx, differentJob.ID, "worker", core.WorkOrderRelease{SessionID: session, Outcome: core.WorkOrderOutcomeChildFailure, FailureDetail: detail, AutomaticRetryLimit: 3, InitialRetryDelay: time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if released.RetrySuppressed || released.NextRetryAt.IsZero() {
			t.Fatalf("different failure %d=%+v", attempt, released)
		}
		if attempt == 0 {
			released.NextRetryAt = time.Now().Add(-time.Second)
			if err = storetestFor(st).UpdateWorkOrder(ctx, released); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// queueEntryFixture is one task with one order in a fresh memory store.
type queueEntryFixture struct {
	t    *testing.T
	ctx  context.Context
	st   *memory
	task core.Task
	id   string
}

// The seeded times differ from each other and from every time a row acts at, so
// an entry copied from the wrong field shows.
var (
	queueEntryCreated  = time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC)
	queueEntrySeeded   = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	queueEntryWindow   = 5 * time.Hour
	queueEntryDeadline = queueEntrySeeded.Add(queueEntryWindow)
)

func newQueueEntryFixture(t *testing.T, stage core.Stage) queueEntryFixture {
	t.Helper()
	f := queueEntryFixture{t: t, ctx: WithActor(WithWorkspace(t.Context(), "demo"), SystemActor()), st: NewMemory().(*memory), id: "queue-entry-order"}
	f.task = core.Task{ID: "queue-entry", Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/queue-entry", State: core.TaskRunning, NextStage: stage, CreatedAt: queueEntryCreated}
	if stage == core.StageVerify {
		f.task.ReviewedHeadSHA, f.task.SetupContract.VerifyStage = "submitted-head", true
	}
	f.ok(f.st.CreateTask(f.ctx, f.task))
	f.ok(f.st.CreateJob(f.ctx, core.Job{ID: f.id, TaskID: f.task.ID, Stage: stage, State: core.JobPending}))
	f.ok(storetestFor(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{ID: f.id, TaskID: f.task.ID, JobID: f.id, Stage: stage, State: core.WorkOrderQueued, HeadSHA: f.task.ReviewedHeadSHA,
		CreatedAt: queueEntryCreated, QueueEnteredAt: queueEntrySeeded, QueueDeadline: queueEntryDeadline}))
	return f
}

func (f queueEntryFixture) ok(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f queueEntryFixture) stored() core.WorkOrder { return f.st.workOrders[f.id] }

// set changes the stored order in place, for a state no command reaches at a
// chosen time.
func (f queueEntryFixture) set(change func(*core.WorkOrder)) core.WorkOrder {
	order := f.stored()
	change(&order)
	f.st.workOrders[f.id] = order
	return order
}

func (f queueEntryFixture) claim(lease, execution time.Duration) core.WorkOrder {
	f.t.Helper()
	session := fmt.Sprintf("session-%d", len(f.st.events[f.task.ID]))
	claimed, err := storetestFor(f.st).ClaimWorkOrder(f.ctx, f.id, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: lease, ExecutionTimeout: execution})
	f.ok(err)
	return claimed
}

func (f queueEntryFixture) release(claimed core.WorkOrder, release core.WorkOrderRelease) core.WorkOrder {
	f.t.Helper()
	release.SessionID = claimed.SessionID
	released, err := storetestFor(f.st).ReleaseWorkerClaim(f.ctx, f.id, claimed.ClaimantID, release)
	f.ok(err)
	if released.State != core.WorkOrderQueued || released.LastAttemptID != claimed.AttemptID {
		f.t.Fatalf("release = %+v, want attempt %s ended", released, claimed.AttemptID)
	}
	return released
}

// requireEvent requires want events of kind for the order.
func (f queueEntryFixture) requireEvent(kind string, want int) {
	f.t.Helper()
	got := 0
	for _, event := range f.st.events[f.task.ID] {
		if event.Kind == kind && event.JobID == f.id {
			got++
		}
	}
	if got != want {
		f.t.Fatalf("%s events = %d, want %d", kind, got, want)
	}
}

func (f queueEntryFixture) requirePair(entered, deadline time.Time) {
	f.t.Helper()
	if order := f.stored(); !order.QueueEnteredAt.Equal(entered) || !order.QueueDeadline.Equal(deadline) {
		f.t.Fatalf("stored queue entry = %s until %s, want %s until %s", order.QueueEnteredAt, order.QueueDeadline, entered, deadline)
	}
}

func (f queueEntryFixture) requireKept() {
	f.t.Helper()
	f.requirePair(queueEntrySeeded, queueEntryDeadline)
}

// requireNow requires an entry between before and the present, with the
// deadline one seeded window later.
func (f queueEntryFixture) requireNow(before time.Time) {
	f.t.Helper()
	entered := f.stored().QueueEnteredAt
	if entered.Before(before) || entered.After(time.Now()) {
		f.t.Fatalf("stored queue entry = %s, want the time of the act after %s", entered, before)
	}
	f.requirePair(entered, entered.Add(queueEntryWindow))
}

// recover applies one due automatic recovery to the stored stop at now.
func (f queueEntryFixture) recover(now time.Time) {
	f.t.Helper()
	order := f.set(func(order *core.WorkOrder) { order.NextAutomaticRecoveryAt = now })
	acted, err := f.st.applyAutomaticRecoveryLocked(f.ctx, f.task.ID, now)
	f.ok(err)
	if got := f.stored(); acted != 1 || got.State != core.WorkOrderQueued || got.RedispatchCount != order.RedispatchCount+1 || got.LastAttemptOutcome != "" {
		f.t.Fatalf("recovery acted %d times and stored %+v, want one recovery", acted, got)
	}
}

// TestQueueEntryWrites calls each memory function that can change a queued
// order's place and checks the queue entry it stores. Only a requeue after a
// claim moves an order back. A never-claimed, rerouted, unblocked, or preempted
// order keeps its entry (DEC-207, DEC-247; component-task-lifecycle rule 5).
func TestQueueEntryWrites(t *testing.T) {
	// at is later than every time the wall clock stamps in a row.
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	recovered := at.Add(config.DefaultWorkOrderQueueTimeout)
	failure := func(detail string, limit int) core.WorkOrderRelease {
		return core.WorkOrderRelease{Reason: "child failed", Outcome: core.WorkOrderOutcomeChildFailure, FailureDetail: detail, InitialRetryDelay: time.Nanosecond, MaximumRetryDelay: time.Nanosecond, AutomaticRetryLimit: limit}
	}
	plain := core.WorkOrderRelease{Reason: "plain release", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}
	checkpoint := plain
	checkpoint.Reason = core.WorkOrderReleaseReasonOperatorCheckpointReached
	checkpoint.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Revise the cited design.", Class: core.WorkOrderCheckpointClassAuthorityConflict,
		Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-queue", CitedVersion: 1}}}

	t.Run("Release", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		f.release(f.claim(time.Hour, time.Hour), plain)
		f.recover(at)
		f.requireEvent("work_order.redispatched", 1)
		f.requirePair(at, recovered)
	})
	for _, claimant := range []string{"worker", core.TaskRunClaimantID("usr-queue")} {
		t.Run("Expiry/"+claimant, func(t *testing.T) {
			f := newQueueEntryFixture(t, core.StageImplement)
			lease := time.Date(2026, 3, 2, 10, 0, 0, 123456789, time.UTC)
			claimed := f.claim(time.Hour, time.Hour)
			order := f.set(func(order *core.WorkOrder) { order.ClaimantID, order.LeaseExpiresAt = claimant, lease })
			projected := ProjectWorkOrderAt(order, at.Add(-2*time.Hour))
			f.st.refreshWorkOrderLocked(f.ctx, order, at.Add(-2*time.Hour))
			f.requireEvent("work_order.expired", 1)
			if stored := f.stored(); stored.State != core.WorkOrderQueued || stored.LastAttemptID != claimed.AttemptID {
				t.Fatalf("expiry stored %+v, want attempt %s ended", stored, claimed.AttemptID)
			}
			entered := lease.Truncate(time.Microsecond)
			f.requirePair(entered, entered.Add(queueEntryWindow))
			f.requirePair(projected.QueueEnteredAt, projected.QueueDeadline)
		})
	}
	t.Run("ExecutionTimeout", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		f.claim(time.Hour, time.Hour)
		passed := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
		order := f.set(func(order *core.WorkOrder) { order.LeaseExpiresAt, order.ExecutionDeadline = passed, passed })
		f.st.refreshWorkOrderLocked(f.ctx, order, passed)
		f.requireEvent("work_order.timed_out", 1)
		f.requireKept()
	})
	t.Run("Authority", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		f.release(f.claim(time.Hour, time.Hour), checkpoint)
		f.st.systemDesigns[memoryScopedKey{workspace: "demo", id: "component-queue"}] = core.SystemDesign{ID: "component-queue", CurrentVersion: 2}
		acted, err := f.st.recoverAnsweredAuthorityLocked(f.ctx, f.task, f.stored(), config.DefaultWorkOrderQueueTimeout, at)
		f.ok(err)
		if !acted || f.stored().Checkpoint != nil {
			t.Fatalf("answered recovery acted=%v and stored %+v, want the stop cleared", acted, f.stored())
		}
		f.requireEvent("work_order.recovered", 1)
		f.requirePair(at, recovered)
	})
	t.Run("Normalize", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		order := f.set(func(order *core.WorkOrder) { order.State = core.WorkOrderStale })
		f.st.refreshWorkOrderLocked(f.ctx, order, at)
		f.requireEvent("work_order.redispatched", 1)
		if stored := f.stored(); stored.State != core.WorkOrderQueued || stored.AutomaticRecoveryCount != 0 || stored.RedispatchCount != 0 {
			t.Fatalf("normalization stored %+v, want a queued order and no recovery", stored)
		}
		f.requireKept()
	})
	t.Run("Redispatch", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		for _, step := range []struct {
			state  core.WorkOrderState
			audits int
		}{{core.WorkOrderStale, 0}, {core.WorkOrderQueued, 1}} {
			before := f.stored()
			if step.state == core.WorkOrderStale {
				before = f.set(func(order *core.WorkOrder) { order.State = core.WorkOrderStale })
			}
			_, err := storetestFor(f.st).RedispatchWorkOrder(f.ctx, f.id, time.Hour)
			if core.RefusalCodeOf(err) != core.OrderNotStaleCode {
				t.Fatalf("redispatch of a stored %s order = %v, want code %q", step.state, err, core.OrderNotStaleCode)
			}
			if stored := f.stored(); stored.State != step.state || !stored.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("the refused redispatch stored %s at %s, want %s unchanged", stored.State, stored.UpdatedAt, step.state)
			}
			f.requireEvent("work_order.redispatched", step.audits)
			f.requireKept()
			if step.state == core.WorkOrderStale {
				f.st.refreshWorkOrderLocked(f.ctx, f.stored(), at)
			}
		}
	})
	t.Run("Routing", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageVerify)
		for _, desired := range []core.WorkOrder{
			{ExecutionTimeoutText: "45m", QueueEnteredAt: at, QueueDeadline: at.Add(time.Hour)},
			{ExecutionTimeoutText: "50m"},
		} {
			before := f.stored().RedispatchCount
			f.set(func(order *core.WorkOrder) { applyFutureRouting(order, desired, at) })
			if stored := f.stored(); stored.ExecutionTimeoutText != desired.ExecutionTimeoutText || stored.RedispatchCount != before+1 || !stored.UpdatedAt.Equal(at) {
				t.Fatalf("routing stored %+v, want timeout %s", stored, desired.ExecutionTimeoutText)
			}
			f.requireKept()
		}
	})
	t.Run("Unblock", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		f.set(func(order *core.WorkOrder) { order.QueueBlockedAt = at.Add(-time.Hour) })
		f.st.resumeDependencyQueueClocksLocked(f.task.ID, at)
		if !f.stored().QueueBlockedAt.IsZero() {
			t.Fatal("the resume left the order blocked")
		}
		f.requirePair(queueEntrySeeded, queueEntryDeadline.Add(time.Hour))
	})
	t.Run("Preempt", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageImplement)
		claimed := f.claim(time.Hour, time.Hour)
		result, err := taskops.ExecuteWorkOrder(f.ctx, Store(f.st), f.task.ID, core.WorkOrderCmdPreempt, func(lease taskops.TaskLease) (WorkOrderPreemptResult, error) {
			return f.st.PreemptWorkOrderCommand(f.ctx, lease, WorkOrderPreemptRequest{WorkOrderID: f.id, RequestID: "queue-entry-preempt", Reason: "queue preempt"})
		})
		f.ok(err)
		if result.RevokedAttemptID != claimed.AttemptID || f.stored().LastAttemptOutcome != core.WorkOrderOutcomePreempted {
			t.Fatalf("preemption = %+v, want attempt %s revoked", result, claimed.AttemptID)
		}
		f.requireEvent("work_order.preempted", 1)
		f.requireKept()
	})
	for _, cause := range []struct {
		name  string
		event string
		stop  func(queueEntryFixture)
	}{
		{"TimedOut", "work_order.recovered", func(f queueEntryFixture) {
			f.claim(time.Hour, time.Hour)
			passed := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
			order := f.set(func(order *core.WorkOrder) { order.ExecutionDeadline = passed })
			if order = f.st.refreshWorkOrderLocked(f.ctx, order, passed); order.State != core.WorkOrderTimedOut {
				f.t.Fatalf("state = %s, want timed out", order.State)
			}
		}},
		{"SpentRetries", "work_order.redispatched", func(f queueEntryFixture) {
			f.release(f.claim(time.Hour, time.Hour), failure("first failure", 1))
			f.release(f.claim(time.Hour, time.Hour), failure("second failure", 1))
			if reason := f.stored().RetrySuppressionReason; reason != core.AttemptRetriesExhaustedReason {
				f.t.Fatalf("suppression reason = %q, want spent retries", reason)
			}
		}},
		{"LostLease", "work_order.redispatched", func(f queueEntryFixture) {
			f.claim(time.Hour, time.Hour)
			passed := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
			order := f.set(func(order *core.WorkOrder) { order.LeaseExpiresAt = passed })
			if order = f.st.refreshWorkOrderLocked(f.ctx, order, passed); order.LastAttemptOutcome != core.WorkOrderOutcomeExpired {
				f.t.Fatalf("outcome = %q, want expired", order.LastAttemptOutcome)
			}
		}},
	} {
		t.Run("Recovery/"+cause.name, func(t *testing.T) {
			f := newQueueEntryFixture(t, core.StageImplement)
			cause.stop(f)
			f.recover(at)
			f.requireEvent(cause.event, 1)
			f.requirePair(at, recovered)
		})
	}

	// A review seat goes through its round's own recovery.
	t.Run("Recovery/ReviewSeat", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageReview)
		f.set(func(order *core.WorkOrder) { order.ReviewRound, order.ReviewSeat = 1, 1 })
		released := f.release(f.claim(time.Hour, time.Hour), plain)
		before := time.Now()
		result, err := storetestFor(f.st).RecoverInterruptedReviewRound(f.ctx, InterruptedReviewRecoveryRequest{TaskID: f.task.ID, RequestID: "queue-entry-seat", Round: 1}, queueEntryWindow)
		f.ok(err)
		if len(result.RecoveredOrders) != 1 || result.RecoveredOrders[0].ID != f.id || !released.QueueEnteredAt.Before(f.stored().QueueEnteredAt) {
			t.Fatalf("seat recovery = %+v, want %s behind its release", result, f.id)
		}
		f.requireEvent("review.seat_recovered", 1)
		f.requireNow(before)
	})

	// Every release of a claim stores the release time, also while the order
	// must wait for a retry or an answer.
	for _, row := range []struct {
		name  string
		event string
		act   func(*testing.T, queueEntryFixture, core.WorkOrder)
	}{
		{"Plain", "work_order.released", func(_ *testing.T, f queueEntryFixture, claimed core.WorkOrder) { f.release(claimed, plain) }},
		{"FailedRetry", "work_order.child_failed", func(t *testing.T, f queueEntryFixture, claimed core.WorkOrder) {
			waiting := failure("first failure", 3)
			waiting.InitialRetryDelay, waiting.MaximumRetryDelay = time.Hour, time.Hour
			if released := f.release(claimed, waiting); released.NextRetryAt.IsZero() || released.Claimable {
				t.Fatalf("failed attempt = %+v, want it waiting for a retry", released)
			}
		}},
		{"HeldStop", "work_order.released", func(t *testing.T, f queueEntryFixture, claimed core.WorkOrder) {
			if released := f.release(claimed, checkpoint); released.Checkpoint == nil || released.Claimable {
				t.Fatalf("held stop = %+v, want its checkpoint", released)
			}
		}},
		{"PlanRevision", PlanRevisionRequestedEventKind, func(t *testing.T, f queueEntryFixture, claimed core.WorkOrder) {
			task := f.st.tasks[f.task.ID]
			task.PlanState = core.PlanNotRequired
			f.st.tasks[f.task.ID] = task
			_, err := taskops.ExecuteWorkOrder(f.ctx, Store(f.st), f.task.ID, core.WorkOrderCmdRequestPlanRevision, func(lease taskops.TaskLease) (PlanRevisionRequestResult, error) {
				return f.st.RequestPlanRevisionCommand(f.ctx, lease, f.id, core.WorkOrderClaimIdentity{ClaimantID: claimed.ClaimantID, SessionID: claimed.SessionID}, "the work needs a plan")
			})
			f.ok(err)
			if stored := f.stored(); stored.LastFailureMessage != core.WorkOrderReleaseReasonPlanRevisionRequested || stored.LastAttemptID != claimed.AttemptID {
				t.Fatalf("plan revision stored %+v, want attempt %s released", stored, claimed.AttemptID)
			}
		}},
	} {
		t.Run("ReleaseTime/"+row.name, func(t *testing.T) {
			f := newQueueEntryFixture(t, core.StageImplement)
			claimed := f.claim(time.Hour, time.Hour)
			before := time.Now()
			row.act(t, f, claimed)
			f.requireEvent(row.event, 1)
			f.requireNow(before)
		})
	}
	t.Run("ReleaseTime/VerificationStop", func(t *testing.T) {
		f := newQueueEntryFixture(t, core.StageVerify)
		claimed := f.claim(time.Hour, time.Hour)
		order := f.stored()
		vc := VerificationContext{ID: "queue-context", TaskID: f.task.ID, WorkOrderID: f.id, ReviewScope: order.ReviewScope, BaselineSHA: order.BaselineSHA, GoverningPins: verificationOrderPins(order),
			Revisions: []core.VerificationRevision{{Repository: f.task.Repo, SHA: order.HeadSHA}}, CreatedAt: queueEntrySeeded}
		completion, err := PrepareVerificationCompletion(f.ctx, f.task, order, core.Job{ID: f.id, TaskID: f.task.ID, Stage: core.StageVerify, State: core.JobRunning},
			[]VerificationRow{verificationRow("verification_contexts", vc.ID, f.task.ID, vc.ID, "", "", "", vc)}, nil,
			VerificationCommand{ContextID: vc.ID, Submission: &VerificationSubmission{Outcome: "operator_action_required"}, SealedCheckpoint: &VerificationCheckpoint{Reason: "the login is missing", RequiredAction: "Sign in."}}, false, at)
		f.ok(err)
		if completion.Order.State != core.WorkOrderQueued || completion.Order.LastAttemptID != claimed.AttemptID || completion.Order.Checkpoint == nil {
			t.Fatalf("verification stop = %+v, want attempt %s released at a checkpoint", completion.Order, claimed.AttemptID)
		}
		f.set(func(stored *core.WorkOrder) { *stored = completion.Order })
		f.requirePair(at, at.Add(queueEntryWindow))
	})
}
