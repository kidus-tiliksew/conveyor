package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func newAggregateOrder(t *testing.T, x Fixture, stages ...core.Stage) core.WorkOrder {
	t.Helper()
	stage := core.StageImplement
	if len(stages) > 0 {
		stage = stages[0]
	}
	task := newAggregateTask(t, x, stage)
	job := core.Job{ID: task.ID + "-" + string(stage) + "-1", TaskID: task.ID, Stage: stage, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
	created, err := CreateStageWorkOrder(x.Context, x.Backend, job, order)
	requireOK(t, err)
	if !created {
		t.Fatal("new stage was not created")
	}
	created, err = CreateStageWorkOrder(x.Context, x.Backend, job, order)
	requireOK(t, err)
	if created {
		t.Fatal("stage creation was not idempotent")
	}
	return order
}

func runWorkOrders(t *testing.T, x Fixture) {
	t.Run("VerifyPolicy", func(t *testing.T) { runVerifyPolicy(t, x) })
	t.Run("VerifyAdmission", func(t *testing.T) { runVerifyAdmission(t, x) })
	t.Run("RecoveryRefusal", func(t *testing.T) { runRecoveryRefusal(t, x) })
	t.Run("RetryOnce", func(t *testing.T) { runRetryOnce(t, x) })
	t.Run("WaitForTask", func(t *testing.T) { runWaitForTask(t, x) })
	t.Run("VerifyPolicyStranded", func(t *testing.T) { runVerifyPolicyStranded(t, x) })
	t.Run("UsageTokenUpdates", func(t *testing.T) { runUsageTokenUpdates(t, x) })
	t.Run("UsageTelemetryRoundTrip", func(t *testing.T) { runUsageTelemetryRoundTrip(t, x) })
	t.Run("UsageTelemetryCreate", func(t *testing.T) { runUsageTelemetryCreate(t, x) })
	t.Run("UsageTelemetrySettlement", func(t *testing.T) { runUsageTelemetrySettlement(t, x) })
	t.Run("UsageTelemetryLateReport", func(t *testing.T) { runUsageTelemetryLateReport(t, x) })
	t.Run("UsageTelemetryDistinctModels", func(t *testing.T) { runUsageTelemetryDistinctModels(t, x) })
	t.Run("ImplementationSubmission", func(t *testing.T) { runImplementationSubmission(t, x) })
	t.Run("ImplementationSubmissionReviewSeats", func(t *testing.T) { runImplementationSubmissionReviewSeats(t, x) })
	t.Run("ImplementationSubmissionNotes", func(t *testing.T) { runImplementationSubmissionNotes(t, x) })
	t.Run("BaseConflictCheck", func(t *testing.T) { runBaseConflictCheck(t, x) })
	t.Run("StoredReadKeepsExpiredClaimUnprojected", func(t *testing.T) { runStoredReadKeepsExpiredClaim(t, x) })
	t.Run("LiveListing", func(t *testing.T) { runLiveWorkOrderListing(t, x) })
	t.Run("LivePages", func(t *testing.T) { runLiveWorkOrderPages(t, x) })
	t.Run("SnapshotFreeFoldReads", func(t *testing.T) { runSnapshotFreeFoldReads(t, x) })
	t.Run("WorkOrderClockPins", func(t *testing.T) { runWorkOrderClockPins(t, x) })
	t.Run("GovernanceSnapshotDedup", func(t *testing.T) { runGovernanceSnapshotDedup(t, x) })
	t.Run("WorkOrderEventsNameAuthority", func(t *testing.T) { runWorkOrderEventsNameAuthority(t, x) })
	t.Run("ClaimSessionReads", func(t *testing.T) { runClaimSessionReads(t, x) })
	t.Run("PlainReleaseRecovery", func(t *testing.T) { runPlainReleaseRecovery(t, x) })
	t.Run("ImplementClaimDesignPins", func(t *testing.T) { runImplementClaimDesignPins(t, x) })
	t.Run("WorkOrderRefusals", func(t *testing.T) { runWorkOrderRefusals(t, x) })
	t.Run("WorkOrderClaimRules", func(t *testing.T) { runWorkOrderClaimRules(t, x) })
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	claim := core.WorkOrderClaim{ClaimantID: "worker", SessionID: "session", ClientToken: "fixture", Lease: time.Minute, ExecutionTimeout: time.Hour}
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	if claimed.AttemptID == "" || claimed.State != core.WorkOrderClaimed {
		t.Fatal("claim did not establish an attempt")
	}
	renewed, err := RenewWorkerClaim(ctx, st, order.ID, "worker", "session", 2*time.Minute)
	requireOK(t, err)
	if renewed.AttemptID != claimed.AttemptID || !renewed.ExecutionDeadline.Equal(claimed.ExecutionDeadline) || !renewed.LeaseExpiresAt.After(claimed.LeaseExpiresAt) {
		t.Fatal("renewal changed the attempt or failed to extend its lease")
	}
	_, err = ReleaseWorkerClaim(ctx, st, order.ID, "worker", core.WorkOrderRelease{SessionID: "session", Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	recovered, err := RecoverWorkOrder(ctx, st, order.ID, "recover-1", time.Hour)
	requireOK(t, err)
	if recovered.State != core.WorkOrderQueued {
		t.Fatal("recovery did not queue order")
	}
	second, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	if second.AttemptID == claimed.AttemptID {
		t.Fatal("reclaim reused attempt identity")
	}
	preempt, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdPreempt, func(lease taskops.TaskLease) (store.WorkOrderPreemptResult, error) {
		return st.PreemptWorkOrderCommand(ctx, lease, store.WorkOrderPreemptRequest{WorkOrderID: order.ID, RequestID: "preempt-1", Reason: "fixture preempt"})
	})
	requireOK(t, err)
	if preempt.RevokedAttemptID != second.AttemptID {
		t.Fatal("preempt retired the wrong attempt")
	}
	if _, err := RenewWorkerClaim(ctx, st, order.ID, "worker", "session", time.Minute); !errors.Is(err, store.ErrWorkOrderPreempted) {
		t.Fatalf("preempted renewal error=%v", err)
	}
	claim.SessionID = "successor"
	_, err = ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	_, err = taskops.New(st).Cancel(ctx, core.Intervention{TaskID: order.TaskID, Action: core.InterventionCancel, ReasonCode: "obsolete"})
	requireOK(t, err)
	if _, err := RenewWorkerClaim(ctx, st, order.ID, "worker", "successor", time.Minute); !errors.Is(err, store.ErrWorkOrderCancelled) {
		t.Fatalf("cancelled renewal error=%v", err)
	}
	orders, err := st.ListTaskWorkOrdersSnapshot(ctx, order.TaskID)
	requireOK(t, err)
	if len(orders) != 1 || orders[0].State != core.WorkOrderCancelled {
		t.Fatal("cancelled order snapshot differs")
	}
	// It confirms designs and decisions in the workspace, so it runs last.
	t.Run("GovernanceReferenceReads", func(t *testing.T) { runGovernanceReferenceReads(t, x) })
}

// runStoredReadKeepsExpiredClaim pins that ListTaskWorkOrdersStored returns a
// claim whose lease or execution deadline has elapsed exactly as stored, while
// the projected read settles it, until the order clock persists the expiry
// (component-work-orders "Stages and order minting"; DEC-62). One-nanosecond
// windows put the expiry in the past before the reads run; no sleep is needed.
func runStoredReadKeepsExpiredClaim(t *testing.T, x Fixture) {
	for _, tc := range []struct {
		name          string
		lease, window time.Duration
		projected     core.WorkOrderState
	}{
		{"LeaseExpired", time.Nanosecond, time.Hour, core.WorkOrderQueued},
		{"DeadlinePassed", time.Hour, time.Nanosecond, core.WorkOrderTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, ctx := x.Backend, x.Context
			order := newAggregateOrder(t, x)
			claim := core.WorkOrderClaim{ClaimantID: "worker", SessionID: "expired", ClientToken: "fixture", Lease: tc.lease, ExecutionTimeout: tc.window}
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
			requireOK(t, err)
			find := func(orders []core.WorkOrder) core.WorkOrder {
				t.Helper()
				for _, candidate := range orders {
					if candidate.ID == order.ID {
						return candidate
					}
				}
				t.Fatalf("order %s missing from %+v", order.ID, orders)
				return core.WorkOrder{}
			}
			storedOrders, err := st.ListTaskWorkOrdersStored(ctx, order.TaskID)
			requireOK(t, err)
			stored := find(storedOrders)
			if stored.State != core.WorkOrderClaimed || stored.SessionID != "expired" || stored.ClaimantID != claimed.ClaimantID || stored.AttemptID != claimed.AttemptID || !stored.LeaseExpiresAt.Equal(claimed.LeaseExpiresAt) || !stored.ExecutionDeadline.Equal(claimed.ExecutionDeadline) {
				t.Fatalf("stored read projected the expired claim: %+v", stored)
			}
			projectedOrders, err := st.ListTaskWorkOrders(ctx, order.TaskID)
			requireOK(t, err)
			if projected := find(projectedOrders); projected.State != tc.projected {
				t.Fatalf("projected read state=%s, want %s", projected.State, tc.projected)
			}
		})
	}
}

// submitImplementation admits SubmitImplementationCommand through the
// submit_for_review command lease, exactly as the work-order service does.
func submitImplementation(x Fixture, command core.WorkOrderCommand, order core.WorkOrder, head string) (core.Job, error) {
	order.State, order.HeadSHA = core.WorkOrderSubmitted, head
	return taskops.ExecuteWorkOrder(x.Context, x.Backend, order.TaskID, command, func(lease taskops.TaskLease) (core.Job, error) {
		return x.Backend.SubmitImplementationCommand(x.Context, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC().Truncate(time.Microsecond)})
	})
}

func submissionSnapshot(t *testing.T, x Fixture, order core.WorkOrder) (core.WorkOrder, map[string]core.JobState, int, core.Task) {
	t.Helper()
	current, err := x.Backend.GetWorkOrder(x.Context, order.ID)
	requireOK(t, err)
	jobs, err := x.Backend.ListJobs(x.Context, order.TaskID)
	requireOK(t, err)
	states := map[string]core.JobState{}
	for _, job := range jobs {
		states[job.ID] = job.State
	}
	events, err := x.Backend.ListEvents(x.Context, order.TaskID)
	requireOK(t, err)
	task, err := x.Backend.GetTask(x.Context, order.TaskID)
	requireOK(t, err)
	return current, states, len(events), task
}

// requireSubmissionRefusedWithoutWrites proves a refused submission rolled
// back the order update as well as the job completion.
func requireSubmissionRefusedWithoutWrites(t *testing.T, x Fixture, order core.WorkOrder, head string, command core.WorkOrderCommand, session string) {
	t.Helper()
	beforeOrder, beforeJobs, beforeEvents, beforeTask := submissionSnapshot(t, x, order)
	attempt := beforeOrder
	attempt.SessionID = session
	if _, err := submitImplementation(x, command, attempt, head); err == nil {
		t.Fatal("submission was not refused")
	}
	afterOrder, afterJobs, afterEvents, afterTask := submissionSnapshot(t, x, order)
	if afterOrder.State != beforeOrder.State || afterOrder.HeadSHA != beforeOrder.HeadSHA || afterOrder.SessionID != beforeOrder.SessionID || afterEvents != beforeEvents || afterTask.ReviewedHeadSHA != beforeTask.ReviewedHeadSHA {
		t.Fatalf("refused submission wrote state: order %s/%q→%s/%q events %d→%d reviewed %q→%q", beforeOrder.State, beforeOrder.HeadSHA, afterOrder.State, afterOrder.HeadSHA, beforeEvents, afterEvents, beforeTask.ReviewedHeadSHA, afterTask.ReviewedHeadSHA)
	}
	for id, state := range beforeJobs {
		if afterJobs[id] != state {
			t.Fatalf("refused submission changed job %s %s→%s", id, state, afterJobs[id])
		}
	}
}

func runImplementationSubmission(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("usr-submit"), OwnerUserID: "usr-submit", SessionID: "submitter", ClientToken: "fixture", Lease: time.Hour, ExecutionTimeout: time.Hour}

	// The order's own job completes even when a newer job is the task's latest.
	order := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	newer := core.Job{ID: order.TaskID + "-review-9-seat-1", TaskID: order.TaskID, Stage: core.StageReview, State: core.JobPending}
	requireOK(t, st.CreateJob(ctx, newer))
	_, _, before, _ := submissionSnapshot(t, x, order)
	completed, err := submitImplementation(x, core.WorkOrderCmdSubmitForReview, claimed, "submitted-head")
	requireOK(t, err)
	if completed.ID != order.JobID || completed.State != core.JobDone || completed.EndedAt.IsZero() {
		t.Fatalf("completed job=%+v", completed)
	}
	current, jobs, after, task := submissionSnapshot(t, x, order)
	if current.State != core.WorkOrderSubmitted || current.HeadSHA != "submitted-head" || jobs[order.JobID] != core.JobDone || jobs[newer.ID] != core.JobPending || task.ReviewedHeadSHA != "submitted-head" {
		t.Fatalf("order=%s/%s jobs=%v reviewed=%s", current.State, current.HeadSHA, jobs, task.ReviewedHeadSHA)
	}
	if after != before+2 {
		t.Fatalf("submission events %d→%d, want work_order.updated and job.updated", before, after)
	}
	events, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	if events[len(events)-2].Kind != "work_order.updated" || events[len(events)-1].Kind != "job.updated" || events[len(events)-1].JobID != order.JobID {
		t.Fatalf("submission events=%s,%s", events[len(events)-2].Kind, events[len(events)-1].Kind)
	}
	// A repeated completion is refused without a duplicate event.
	requireSubmissionRefusedWithoutWrites(t, x, order, "submitted-head", core.WorkOrderCmdSubmitForReview, "submitter")

	// A non-running job refuses and rolls back the already-applied order
	// update in the same transaction.
	failed := newAggregateOrder(t, x)
	_, err = ClaimWorkOrder(ctx, st, failed.ID, claim)
	requireOK(t, err)
	requireOK(t, st.UpdateJob(ctx, core.Job{ID: failed.JobID, TaskID: failed.TaskID, Stage: core.StageImplement, State: core.JobFailed, EndedAt: time.Now().UTC()}))
	requireSubmissionRefusedWithoutWrites(t, x, failed, "submitted-head", core.WorkOrderCmdSubmitForReview, "submitter")

	// Foreign sessions and a lease admitted for another command are refused.
	foreign := newAggregateOrder(t, x)
	foreign, err = ClaimWorkOrder(ctx, st, foreign.ID, claim)
	requireOK(t, err)
	requireSubmissionRefusedWithoutWrites(t, x, foreign, "submitted-head", core.WorkOrderCmdSubmitForReview, "intruder")
	requireSubmissionRefusedWithoutWrites(t, x, foreign, "submitted-head", core.WorkOrderCmdCreate, "submitter")
	if _, err = submitImplementation(x, core.WorkOrderCmdSubmitForReview, foreign, ""); err == nil {
		t.Fatal("submission without a head was accepted")
	}
	completed, err = submitImplementation(x, core.WorkOrderCmdSubmitForReview, foreign, "foreign-head")
	requireOK(t, err)
	if completed.ID != foreign.JobID {
		t.Fatalf("completed job=%s", completed.ID)
	}
}

// submitImplementationReviewSeats admits SubmitImplementationCommand with a
// review seat declaration through the submit_for_review command lease
// (feature-review-seat-minimum RS-4).
func submitImplementationReviewSeats(x Fixture, command core.WorkOrderCommand, order core.WorkOrder, head string, seats store.SubmissionReviewSeats) (core.Job, error) {
	order.State, order.HeadSHA = core.WorkOrderSubmitted, head
	return taskops.ExecuteWorkOrder(x.Context, x.Backend, order.TaskID, command, func(lease taskops.TaskLease) (core.Job, error) {
		return x.Backend.SubmitImplementationCommand(x.Context, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC().Truncate(time.Microsecond), ReviewSeats: seats})
	})
}

// submissionUpdatePayload is the order's newest work_order.updated payload.
func submissionUpdatePayload(t *testing.T, x Fixture, order core.WorkOrder) map[string]json.RawMessage {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, order.TaskID)
	requireOK(t, err)
	for i := len(events) - 1; i >= 0; i-- {
		var payload map[string]json.RawMessage
		if events[i].Kind != "work_order.updated" || json.Unmarshal(events[i].Payload, &payload) != nil || string(payload["id"]) != `"`+order.ID+`"` {
			continue
		}
		return payload
	}
	t.Fatalf("no work_order.updated event for %s", order.ID)
	return nil
}

// requireDeclaredReviewSeats reads the stored declaration through both the
// exact and list reads.
func requireDeclaredReviewSeats(t *testing.T, x Fixture, order core.WorkOrder, want *int) {
	t.Helper()
	current, err := x.Backend.GetWorkOrder(x.Context, order.ID)
	requireOK(t, err)
	listed, err := x.Backend.ListTaskWorkOrders(x.Context, order.TaskID)
	requireOK(t, err)
	var fromList *int
	found := false
	for _, candidate := range listed {
		if candidate.ID == order.ID {
			fromList, found = candidate.DeclaredReviewSeats, true
		}
	}
	for label, got := range map[string]*int{"get": current.DeclaredReviewSeats, "list": fromList} {
		if (want == nil) != (got == nil) || (want != nil && *want != *got) {
			t.Fatalf("%s declared_review_seats=%s, want %s (listed=%t)", label, core.JSONPayload(got), core.JSONPayload(want), found)
		}
	}
}

// runImplementationSubmissionReviewSeats proves the submission-only writer of
// declared_review_seats: an accepted declaration is written atomically with
// the order update and its event and survives later metadata updates, caller
// pointers cannot alter stored state, omission stays null, an unused refresh
// count is recorded only in the event, and every refusal rolls back
// (feature-review-seat-minimum RS-4).
func runImplementationSubmissionReviewSeats(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("usr-seats"), OwnerUserID: "usr-seats", SessionID: "seats", ClientToken: "fixture", Lease: time.Hour, ExecutionTimeout: time.Hour}
	three := 3

	accepted := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, accepted.ID, claim)
	requireOK(t, err)
	// A caller-supplied order field is never the writer.
	claimed.DeclaredReviewSeats = &three
	declared := 2
	_, err = submitImplementationReviewSeats(x, core.WorkOrderCmdSubmitForReview, claimed, "seats-head", store.SubmissionReviewSeats{Declared: &declared})
	requireOK(t, err)
	declared = 9
	two := 2
	requireDeclaredReviewSeats(t, x, accepted, &two)
	payload := submissionUpdatePayload(t, x, accepted)
	if string(payload["declared_review_seats"]) != "2" || string(payload["state"]) != `"submitted"` || payload["review_seats"] != nil || payload["review_seats_applied"] != nil {
		t.Fatalf("accepted submission payload=%s", core.JSONPayload(payload))
	}
	current, err := st.GetWorkOrder(ctx, accepted.ID)
	requireOK(t, err)
	*current.DeclaredReviewSeats = 8
	requireDeclaredReviewSeats(t, x, accepted, &two)
	// A later metadata update cannot replace or clear the declaration, and
	// its event carries the stored value.
	current.Progress = "metadata"
	current.DeclaredReviewSeats = &three
	requireOK(t, UpdateWorkOrder(ctx, st, current))
	requireDeclaredReviewSeats(t, x, accepted, &two)
	if payload = submissionUpdatePayload(t, x, accepted); string(payload["declared_review_seats"]) != "2" {
		t.Fatalf("metadata update payload=%s", core.JSONPayload(payload))
	}
	current.DeclaredReviewSeats = nil
	current.Progress = "metadata-clear"
	requireOK(t, UpdateWorkOrder(ctx, st, current))
	requireDeclaredReviewSeats(t, x, accepted, &two)

	// Omission keeps the column null and the event shape unchanged.
	omitted := newAggregateOrder(t, x)
	claimed, err = ClaimWorkOrder(ctx, st, omitted.ID, claim)
	requireOK(t, err)
	_, err = submitImplementationReviewSeats(x, core.WorkOrderCmdSubmitForReview, claimed, "seats-head", store.SubmissionReviewSeats{})
	requireOK(t, err)
	requireDeclaredReviewSeats(t, x, omitted, nil)
	if payload = submissionUpdatePayload(t, x, omitted); payload["declared_review_seats"] != nil || payload["review_seats"] != nil || payload["review_seats_applied"] != nil {
		t.Fatalf("omitted submission payload=%s", core.JSONPayload(payload))
	}

	// An unused refresh count is recorded in the event only.
	unused := newAggregateOrder(t, x)
	claimed, err = ClaimWorkOrder(ctx, st, unused.ID, claim)
	requireOK(t, err)
	four := 4
	_, err = submitImplementationReviewSeats(x, core.WorkOrderCmdSubmitForReview, claimed, "seats-head", store.SubmissionReviewSeats{Unused: &four})
	requireOK(t, err)
	requireDeclaredReviewSeats(t, x, unused, nil)
	if payload = submissionUpdatePayload(t, x, unused); payload["declared_review_seats"] != nil || string(payload["review_seats"]) != "4" || string(payload["review_seats_applied"]) != "false" || string(payload["state"]) != `"submitted"` {
		t.Fatalf("unused submission payload=%s", core.JSONPayload(payload))
	}

	// Refusals write nothing: invalid counts, a non-running job after the
	// order update, a foreign session, and a lease for another command.
	refused := newAggregateOrder(t, x)
	refusedClaim, err := ClaimWorkOrder(ctx, st, refused.ID, claim)
	requireOK(t, err)
	zero := 0
	for _, seats := range []store.SubmissionReviewSeats{{Declared: &zero}, {Unused: &zero}, {Declared: &two, Unused: &four}} {
		beforeOrder, _, beforeEvents, _ := submissionSnapshot(t, x, refused)
		if _, err = submitImplementationReviewSeats(x, core.WorkOrderCmdSubmitForReview, refusedClaim, "seats-head", seats); err == nil {
			t.Fatalf("invalid review seats %+v accepted", seats)
		}
		afterOrder, _, afterEvents, _ := submissionSnapshot(t, x, refused)
		if afterOrder.State != beforeOrder.State || afterEvents != beforeEvents {
			t.Fatalf("invalid review seats wrote state")
		}
	}
	for _, attempt := range []struct {
		session string
		command core.WorkOrderCommand
	}{{"intruder", core.WorkOrderCmdSubmitForReview}, {"seats", core.WorkOrderCmdCreate}} {
		beforeOrder, _, beforeEvents, _ := submissionSnapshot(t, x, refused)
		foreign := refusedClaim
		foreign.SessionID = attempt.session
		if _, err = submitImplementationReviewSeats(x, attempt.command, foreign, "seats-head", store.SubmissionReviewSeats{Declared: &two}); err == nil {
			t.Fatalf("submission %+v accepted", attempt)
		}
		afterOrder, _, afterEvents, _ := submissionSnapshot(t, x, refused)
		if afterOrder.State != beforeOrder.State || afterEvents != beforeEvents {
			t.Fatal("refused submission wrote state")
		}
		requireDeclaredReviewSeats(t, x, refused, nil)
	}
	requireOK(t, st.UpdateJob(ctx, core.Job{ID: refused.JobID, TaskID: refused.TaskID, Stage: core.StageImplement, State: core.JobFailed, EndedAt: time.Now().UTC()}))
	beforeOrder, _, beforeEvents, _ := submissionSnapshot(t, x, refused)
	if _, err = submitImplementationReviewSeats(x, core.WorkOrderCmdSubmitForReview, refusedClaim, "seats-head", store.SubmissionReviewSeats{Declared: &two}); err == nil {
		t.Fatal("submission with a failed job accepted")
	}
	afterOrder, _, afterEvents, _ := submissionSnapshot(t, x, refused)
	if afterOrder.State != beforeOrder.State || afterOrder.HeadSHA != beforeOrder.HeadSHA || afterEvents != beforeEvents {
		t.Fatal("failed job submission did not roll back")
	}
	requireDeclaredReviewSeats(t, x, refused, nil)
}

// submitImplementationNotes admits SubmitImplementationCommand with
// submission notes through the submit_for_review command lease.
func submitImplementationNotes(x Fixture, order core.WorkOrder, head, notes string) (core.Job, error) {
	order.State, order.HeadSHA = core.WorkOrderSubmitted, head
	return taskops.ExecuteWorkOrder(x.Context, x.Backend, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return x.Backend.SubmitImplementationCommand(x.Context, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC().Truncate(time.Microsecond), SubmissionNotes: notes})
	})
}

// requireCompactSubmissionNotes reads the task's compact events and checks
// the notes that reviewers of head receive.
func requireCompactSubmissionNotes(t *testing.T, x Fixture, order core.WorkOrder, head, want string) {
	t.Helper()
	events, err := x.Backend.ListCompactEvents(x.Context, order.TaskID)
	requireOK(t, err)
	if got := store.LatestSubmissionNotes(events, head); got != want {
		t.Fatalf("compact submission notes at %s = %d bytes %.40q, want %d bytes %.40q", head, len(got), got, len(want), want)
	}
}

// runImplementationSubmissionNotes proves that submission notes commit with
// the submission's work_order.updated event, read back unchanged through
// ListCompactEvents, survive later updates of the submitted order, add no
// key when omitted, and are refused without any write when they are too
// long or hold a control character, identically on every backend.
func runImplementationSubmissionNotes(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("usr-notes"), OwnerUserID: "usr-notes", SessionID: "notes", ClientToken: "fixture", Lease: time.Hour, ExecutionTimeout: time.Hour}

	accepted := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, accepted.ID, claim)
	requireOK(t, err)
	notes := "Done criteria:\n\t1. Notes round-trip \"quoted\" — ünïcode ✓\r\n2. <b>not html</b> & {\"json\": true}"
	_, err = submitImplementationNotes(x, claimed, "notes-head", "  \n"+notes+"\n  ")
	requireOK(t, err)
	payload := submissionUpdatePayload(t, x, accepted)
	var stored string
	if json.Unmarshal(payload["submission_notes"], &stored) != nil || stored != notes || string(payload["state"]) != `"submitted"` {
		t.Fatalf("accepted submission payload=%s", core.JSONPayload(payload))
	}
	requireCompactSubmissionNotes(t, x, accepted, "notes-head", notes)
	requireCompactSubmissionNotes(t, x, accepted, "", notes)
	requireCompactSubmissionNotes(t, x, accepted, "other-head", "")
	// A later update of the submitted order writes a work_order.updated
	// event without notes. It is not a submission and keeps the notes.
	current, err := st.GetWorkOrder(ctx, accepted.ID)
	requireOK(t, err)
	current.Progress = "after submission"
	requireOK(t, UpdateWorkOrder(ctx, st, current))
	if payload = submissionUpdatePayload(t, x, accepted); payload["submission_notes"] != nil {
		t.Fatalf("metadata update payload=%s", core.JSONPayload(payload))
	}
	requireCompactSubmissionNotes(t, x, accepted, "notes-head", notes)

	// Notes of exactly the byte limit, in multibyte characters, are kept whole.
	limit := strings.Repeat("é", store.MaxSubmissionNotesBytes/2)
	full := newAggregateOrder(t, x)
	claimed, err = ClaimWorkOrder(ctx, st, full.ID, claim)
	requireOK(t, err)
	_, err = submitImplementationNotes(x, claimed, "full-head", limit)
	requireOK(t, err)
	requireCompactSubmissionNotes(t, x, full, "full-head", limit)

	// Omitted and blank notes add no key, so the payload keeps its old shape.
	omitted := newAggregateOrder(t, x)
	claimed, err = ClaimWorkOrder(ctx, st, omitted.ID, claim)
	requireOK(t, err)
	_, err = submitImplementationNotes(x, claimed, "omitted-head", " \n\t ")
	requireOK(t, err)
	if payload = submissionUpdatePayload(t, x, omitted); payload["submission_notes"] != nil {
		t.Fatalf("omitted submission payload=%s", core.JSONPayload(payload))
	}
	requireCompactSubmissionNotes(t, x, omitted, "omitted-head", "")

	// Too long or malformed notes are refused before any write.
	refused := newAggregateOrder(t, x)
	refusedClaim, err := ClaimWorkOrder(ctx, st, refused.ID, claim)
	requireOK(t, err)
	for label, bad := range map[string]string{
		"one byte over": strings.Repeat("a", store.MaxSubmissionNotesBytes+1),
		"nul":           "before\x00after",
		"escape":        "colour \x1b[31m",
		"invalid utf-8": "bad \xff byte",
	} {
		beforeOrder, beforeJobs, beforeEvents, _ := submissionSnapshot(t, x, refused)
		if _, err = submitImplementationNotes(x, refusedClaim, "refused-head", bad); err == nil {
			t.Fatalf("%s notes accepted", label)
		}
		var refusal *core.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s notes error %T %v is not a typed refusal", label, err, err)
		}
		afterOrder, afterJobs, afterEvents, _ := submissionSnapshot(t, x, refused)
		if afterOrder.State != beforeOrder.State || afterOrder.HeadSHA != beforeOrder.HeadSHA || afterEvents != beforeEvents || afterJobs[refused.JobID] != beforeJobs[refused.JobID] {
			t.Fatalf("%s notes wrote state", label)
		}
	}
	requireCompactSubmissionNotes(t, x, refused, "", "")
}

// liveQueueOrder returns the live orders among orders in queue order: oldest
// queue entry first, then by ID. It sorts apart from the store under test.
func liveQueueOrder(orders []core.WorkOrder) []core.WorkOrder {
	var live []core.WorkOrder
	for _, order := range orders {
		if order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed || order.State == core.WorkOrderStale || order.State == core.WorkOrderTimedOut {
			live = append(live, order)
		}
	}
	sort.SliceStable(live, func(i, j int) bool {
		if !live[i].QueueEnteredAt.Equal(live[j].QueueEnteredAt) {
			return live[i].QueueEnteredAt.Before(live[j].QueueEnteredAt)
		}
		return live[i].ID < live[j].ID
	})
	return live
}

func orderIDs(orders []core.WorkOrder) []string {
	ids := make([]string, 0, len(orders))
	for _, order := range orders {
		ids = append(ids, order.ID)
	}
	return ids
}

// runLiveWorkOrderListing stores one order in each of the six states a
// command reaches, one order waiting past its stored queue deadline, and one
// that entered the queue before every order created ahead of it. It proves ListLiveWorkOrders returns exactly the queued, claimed, and
// timed-out ones, oldest queue entry first and then by ID, isolated to the
// workspace
// (component-work-orders, Listing). The waiting order stays queued and
// listed: the retired queue clock no longer marks it stale
// (component-work-orders invariant 5).
func runLiveWorkOrderListing(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	claim := func(order core.WorkOrder, session string) core.WorkOrder {
		t.Helper()
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		return claimed
	}
	queued := newAggregateOrder(t, x)
	// The last order created entered the queue first, so creation order and
	// queue order differ.
	early := time.Now().UTC().Truncate(time.Microsecond).Add(-24 * time.Hour)
	first := seedQueuedOrder(t, x, core.StageImplement, early.Add(48*time.Hour), early)
	claimed := claim(newAggregateOrder(t, x), "live-claimed")
	waiting := newAggregateOrder(t, x)
	_, err := taskops.ExecuteWorkOrder(ctx, st, waiting.TaskID, core.WorkOrderCmdTimeout, func(lease taskops.TaskLease) (int, error) {
		return st.ApplyWorkOrderClock(ctx, lease, waiting.TaskID, waiting.QueueDeadline.Add(time.Second))
	})
	requireOK(t, err)
	timedOut, err := st.GetWorkOrder(ctx, newAggregateOrder(t, x).ID)
	requireOK(t, err)
	timedOut.State = core.WorkOrderTimedOut
	requireOK(t, UpdateWorkOrder(ctx, st, timedOut, core.WorkOrderCmdTimeout))
	submitted := claim(newAggregateOrder(t, x), "live-submitted")
	submitted.State = core.WorkOrderSubmitted
	requireOK(t, UpdateWorkOrder(ctx, st, submitted, core.WorkOrderCmdSubmitForReview))
	completed := claim(newAggregateOrder(t, x, core.StageSpec), "live-completed")
	completed.State = core.WorkOrderCompleted
	requireOK(t, UpdateWorkOrder(ctx, st, completed, core.WorkOrderCmdSubmitSpec))
	cancelled, err := st.GetWorkOrder(ctx, newAggregateOrder(t, x).ID)
	requireOK(t, err)
	cancelled.State = core.WorkOrderCancelled
	requireOK(t, UpdateWorkOrder(ctx, st, cancelled, core.WorkOrderCmdCancel))

	seeded := map[string]core.WorkOrderState{
		first.ID: core.WorkOrderQueued, queued.ID: core.WorkOrderQueued, claimed.ID: core.WorkOrderClaimed, waiting.ID: core.WorkOrderQueued, timedOut.ID: core.WorkOrderTimedOut,
		submitted.ID: core.WorkOrderSubmitted, completed.ID: core.WorkOrderCompleted, cancelled.ID: core.WorkOrderCancelled,
	}
	for id, want := range seeded {
		got, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		if got.State != want {
			t.Fatalf("seeded order %s state=%s, want %s", id, got.State, want)
		}
	}
	all, err := st.ListWorkOrders(ctx)
	requireOK(t, err)
	want := orderIDs(liveQueueOrder(all))
	if len(want) == 0 || want[0] != first.ID {
		t.Fatalf("live orders by queue entry=%v, want %s first", want, first.ID)
	}
	live, err := st.ListLiveWorkOrders(ctx)
	requireOK(t, err)
	got := make([]string, 0, len(live))
	listed := map[string]bool{}
	for _, order := range live {
		got = append(got, order.ID)
		listed[order.ID] = true
	}
	if !equalStrings(got, want) {
		t.Fatalf("ListLiveWorkOrders=%v, want the live orders of ListWorkOrders by queue entry %v", got, want)
	}
	for id, state := range seeded {
		live := state == core.WorkOrderQueued || state == core.WorkOrderClaimed || state == core.WorkOrderStale || state == core.WorkOrderTimedOut
		if listed[id] != live {
			t.Fatalf("order %s in state %s listed=%v, want %v", id, state, listed[id], live)
		}
	}
	foreign, err := st.ListLiveWorkOrders(store.WithWorkspace(ctx, x.Workspace+"-live-foreign"))
	requireOK(t, err)
	for _, order := range foreign {
		if _, ok := seeded[order.ID]; ok {
			t.Fatalf("foreign workspace listed order %s", order.ID)
		}
	}
}

// case: WOL-007
// case: WOL-009
func runLiveWorkOrderPages(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	for range 4 {
		newAggregateOrder(t, x, core.StageVerify)
	}
	newAggregateOrder(t, x, core.StageImplement)
	// One order entered the queue before every order created ahead of it, so
	// creation order and queue order differ.
	early := time.Now().UTC().Truncate(time.Microsecond).Add(-72 * time.Hour)
	requeued := seedQueuedOrder(t, x, core.StageVerify, early.Add(96*time.Hour), early)
	stored, err := st.ListWorkOrders(ctx)
	requireOK(t, err)
	all := liveQueueOrder(stored)
	if len(all) == 0 || all[0].ID != requeued.ID {
		t.Fatalf("live queue=%v, want %s first", orderIDs(all), requeued.ID)
	}
	for _, filter := range []struct {
		stage core.Stage
		state string
	}{{core.StageVerify, "queued"}, {core.StageVerify, ""}, {"", "queued"}, {"", ""}} {
		var want []string
		for _, item := range all {
			if (filter.stage == "" || item.Stage == filter.stage) && (filter.state == "" || string(item.State) == filter.state) {
				want = append(want, item.ID)
			}
		}
		var got []string
		now := time.Now().UTC().Truncate(time.Microsecond)
		for offset := 0; ; offset += 2 {
			items, total, err := st.ListLiveWorkOrderPage(ctx, store.LiveWorkOrderQuery{Stage: filter.stage, State: filter.state, Now: now, Limit: 2, Offset: offset})
			requireOK(t, err)
			if total != len(want) {
				t.Fatalf("filter %+v total=%d want=%d", filter, total, len(want))
			}
			for _, item := range items {
				got = append(got, item.ID)
				if item.GovernanceSnapshot != nil || item.ServedRequirementSnapshot != nil {
					t.Fatal("page exposed snapshots")
				}
			}
			if len(items) == 0 {
				break
			}
		}
		if !equalStrings(got, want) {
			t.Fatalf("filter %+v got=%v want=%v", filter, got, want)
		}
	}
	foreign, total, err := st.ListLiveWorkOrderPage(store.WithWorkspace(ctx, x.Workspace+"-pages-foreign"), store.LiveWorkOrderQuery{Now: time.Now(), Limit: 2})
	requireOK(t, err)
	if total != 0 || len(foreign) != 0 {
		t.Fatalf("foreign page=%v total=%d", foreign, total)
	}
	t.Run("CandidateKeysetTiedTimes", func(t *testing.T) {
		at := time.Date(2025, 1, 2, 3, 4, 5, 123456000, time.UTC)
		want := make([]string, 0, 4)
		for range 4 {
			task := newAggregateTask(t, x, core.StageVerify)
			id := task.ID + "-verify-keyset"
			job := core.Job{ID: id, TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}
			order := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageVerify, State: core.WorkOrderQueued, CreatedAt: at, QueueEnteredAt: at, HeadSHA: task.ReviewedHeadSHA}
			created, err := CreateStageWorkOrder(ctx, st, job, order)
			requireOK(t, err)
			if !created {
				t.Fatal("order not created")
			}
			want = append(want, id)
		}
		sort.Strings(want)
		var after *store.WorkOrderKey
		var got []string
		seen := map[string]bool{}
		for {
			items, _, err := st.ListLiveWorkOrderPage(ctx, store.LiveWorkOrderQuery{Stage: core.StageVerify, State: "claimable", Candidates: true, Now: time.Now().UTC().Truncate(time.Microsecond), Limit: 2, After: after})
			requireOK(t, err)
			if len(items) == 0 {
				break
			}
			for _, item := range items {
				if seen[item.ID] || after != nil && (item.QueueEnteredAt.Before(after.QueueEnteredAt) || item.QueueEnteredAt.Equal(after.QueueEnteredAt) && item.ID <= after.ID) {
					t.Fatalf("repeated or unordered candidate: %+v after %+v", item, after)
				}
				seen[item.ID] = true
				if item.QueueEnteredAt.Equal(at) {
					got = append(got, item.ID)
				}
				after = &store.WorkOrderKey{QueueEnteredAt: item.QueueEnteredAt, ID: item.ID}
			}
		}
		if !equalStrings(got, want) {
			t.Fatalf("tied candidates=%v want=%v", got, want)
		}
	})
	measured := store.LiveWorkOrderQuery{Stage: core.StageVerify, State: "queued", Now: time.Now().UTC().Truncate(time.Microsecond), Limit: 1}
	if x.DrainReadRows != nil {
		x.DrainReadRows()
		_, _, err = st.ListLiveWorkOrderPage(ctx, measured)
		requireOK(t, err)
		if rows := x.DrainReadRows()["ListLiveWorkOrderPage"]; rows > 4 {
			t.Fatalf("page read %d database rows for one item", rows)
		}
	}
	if x.DrainReadBytes != nil {
		x.DrainReadBytes()
		_, _, err = st.ListLiveWorkOrderPage(ctx, measured)
		requireOK(t, err)
		if size := x.DrainReadBytes()["ListLiveWorkOrderPage"]; size >= ClaimSessionSnapshotBytes {
			t.Fatalf("page read %d database bytes", size)
		}
	}
	order := newAggregateOrder(t, x)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "run:page-test", SessionID: "page-clock", ClientToken: "page-clock", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	items, _, err := st.ListLiveWorkOrderPage(ctx, store.LiveWorkOrderQuery{Stage: core.StageImplement, State: "queued", Now: claimed.LeaseExpiresAt, Limit: 200})
	requireOK(t, err)
	found := false
	for _, item := range items {
		if item.ID == order.ID {
			found = item.State == core.WorkOrderQueued && item.Claimable
		}
	}
	if !found {
		t.Fatal("lease expiry at the bound instant did not queue the order")
	}
	// case: WOL-007
	lookup := func(id, state string, at time.Time, candidates bool) (core.WorkOrder, bool) {
		t.Helper()
		for offset := 0; ; offset += 100 {
			page, _, err := st.ListLiveWorkOrderPage(ctx, store.LiveWorkOrderQuery{Stage: core.StageImplement, State: state, Now: at, Limit: 100, Offset: offset, Candidates: candidates})
			requireOK(t, err)
			for _, item := range page {
				if item.ID == id {
					return item, true
				}
			}
			if len(page) < 100 {
				return core.WorkOrder{}, false
			}
		}
	}
	simultaneous := newAggregateOrder(t, x)
	both, err := ClaimWorkOrder(ctx, st, simultaneous.ID, core.WorkOrderClaim{ClaimantID: "run:page-test", SessionID: "both", ClientToken: "both", Lease: time.Minute, ExecutionTimeout: time.Minute})
	requireOK(t, err)
	if item, ok := lookup(simultaneous.ID, "timed_out", both.ExecutionDeadline, false); !ok || item.State != core.WorkOrderTimedOut || item.Claimable {
		t.Fatalf("simultaneous expiry=%+v present=%v", item, ok)
	}
	if _, ok := lookup(simultaneous.ID, "claimable", both.ExecutionDeadline, true); ok {
		t.Fatal("execution-expired order was claimable")
	}
	nonUser := newAggregateOrder(t, x)
	worker, err := ClaimWorkOrder(ctx, st, nonUser.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: "non-user", ClientToken: "non-user", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	if item, ok := lookup(nonUser.ID, "queued", worker.LeaseExpiresAt, false); !ok || item.Claimable {
		t.Fatalf("non-user lease expiry=%+v present=%v", item, ok)
	}
	if _, ok := lookup(nonUser.ID, "claimable", worker.LeaseExpiresAt, true); ok {
		t.Fatal("non-user expired lease was claimable")
	}
	retry := newAggregateOrder(t, x)
	_, err = ClaimWorkOrder(ctx, st, retry.ID, core.WorkOrderClaim{ClaimantID: "run:page-test", SessionID: "retry", ClientToken: "retry", Lease: time.Minute, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	released, err := ReleaseWorkerClaim(ctx, st, retry.ID, "", core.WorkOrderRelease{SessionID: "retry", Reason: "failure", Outcome: core.WorkOrderOutcomeChildFailure})
	requireOK(t, err)
	if released.NextRetryAt.IsZero() {
		t.Fatal("failure did not schedule retry")
	}
	if _, ok := lookup(retry.ID, "claimable", released.NextRetryAt.Add(-time.Microsecond), true); ok {
		t.Fatal("early retry was claimable")
	}
	if item, ok := lookup(retry.ID, "claimable", released.NextRetryAt, true); !ok || !item.Claimable {
		t.Fatalf("due retry=%+v present=%v", item, ok)
	}
	stale := newAggregateOrder(t, x)
	if x.SeedStoredStaleWorkOrder == nil {
		t.Fatal("legacy stale fixture unavailable")
	}
	x.SeedStoredStaleWorkOrder(t, ctx, stale.ID, true, time.Time{})
	if item, ok := lookup(stale.ID, "claimable", time.Now().UTC(), true); !ok || item.State != core.WorkOrderQueued || !item.Claimable {
		t.Fatalf("legacy stale=%+v present=%v", item, ok)
	}
}

// foldGovernanceBytes is the size of the design body each snapshot-bearing
// fixture order pins. It dominates the encoded snapshot, so a read that
// decodes even one snapshot reports at least this many bytes.
const foldGovernanceBytes = 64 << 10

// snapshotBytes sums the encoded served-requirement and governance snapshots
// that a read returned. A durable backend fills either field only by decoding
// the selected column, so zero means the read selected neither body.
func snapshotBytes(t *testing.T, orders []core.WorkOrder) int {
	t.Helper()
	total := 0
	for _, order := range orders {
		if order.ServedRequirementSnapshot != nil {
			encoded, err := json.Marshal(order.ServedRequirementSnapshot)
			requireOK(t, err)
			total += len(encoded)
		}
		if order.GovernanceSnapshot != nil {
			encoded, err := json.Marshal(order.GovernanceSnapshot)
			requireOK(t, err)
			total += len(encoded)
		}
	}
	return total
}

// withoutSnapshots returns copies of orders with both authority snapshots
// cleared, the shape every snapshot-free read must return.
func withoutSnapshots(orders []core.WorkOrder) []core.WorkOrder {
	out := make([]core.WorkOrder, len(orders))
	for i, order := range orders {
		order.ServedRequirementSnapshot, order.GovernanceSnapshot = nil, nil
		order.GovernanceSnapshotDigest = ""
		out[i] = order
	}
	return out
}

func ordersOfTasks(orders []core.WorkOrder, taskIDs ...string) []core.WorkOrder {
	wanted := map[string]bool{}
	for _, id := range taskIDs {
		wanted[id] = true
	}
	out := []core.WorkOrder{}
	for _, order := range orders {
		if wanted[order.TaskID] {
			out = append(out, order)
		}
	}
	return out
}

func requireSameOrders(t *testing.T, label string, got, want []core.WorkOrder) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	requireOK(t, err)
	wantJSON, err := json.Marshal(want)
	requireOK(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s differs from the full read without snapshots:\ngot  %s\nwant %s", label, gotJSON, wantJSON)
	}
}

// runSnapshotFreeFoldReads seeds orders that pin served-requirement and
// 64 KiB governance snapshots on several tasks, and proves the fold reads the
// dispatcher and the live list use decode no snapshot byte, return only the
// requested task's rows, and otherwise equal the full read. Review readiness
// gives the same answer over the task-scoped read as over the workspace read,
// for a pending and a sealed verify order (component-work-orders invariants 23
// and 59).
func runSnapshotFreeFoldReads(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	governance := core.GovernanceSnapshot{
		Designs:                []core.GovernanceDesignContext{{ID: "component-fold-fixture", Title: "Fold fixture", Category: "component", Version: 1, Content: strings.Repeat("g", foldGovernanceBytes), Governs: []core.GovernedScope{}}},
		Decisions:              []core.Decision{},
		PendingDesignProposals: []core.PendingSystemDesignProposal{},
	}
	served := []core.ServedRequirementContext{{ID: "req-fold-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the fold"}}}}
	pinned := func(name string, complete bool) core.WorkOrder {
		t.Helper()
		order := newAggregateOrder(t, x, core.StageVerify)
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "fold-" + name, ClientToken: "fold-" + name, Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: served, Governance: &governance})
		requireOK(t, err)
		if complete {
			claimed.State = core.WorkOrderCompleted
			requireOK(t, UpdateWorkOrder(ctx, st, claimed, core.WorkOrderCmdSubmitVerification))
		}
		stored, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		if stored.GovernanceSnapshot == nil || len(stored.GovernanceSnapshot.Designs) != 1 || len(stored.GovernanceSnapshot.Designs[0].Content) != foldGovernanceBytes || stored.ServedRequirementSnapshot == nil {
			t.Fatalf("GetWorkOrder lost the pinned snapshots of %s: %+v", order.ID, stored.GovernanceSnapshot)
		}
		return stored
	}
	live := pinned("live", false)
	completed := pinned("completed", true)
	foreign := pinned("foreign", false)
	// case: WOL-005
	// Locate the snapshot-bearing live order, then measure that exact row
	// with separate reads because both drains consume the same ledger.
	query := store.LiveWorkOrderQuery{Stage: core.StageVerify, State: "claimed", Now: time.Now().UTC().Truncate(time.Microsecond), Limit: 1}
	for {
		items, total, err := st.ListLiveWorkOrderPage(ctx, query)
		requireOK(t, err)
		if len(items) == 0 {
			t.Fatalf("pinned order %s absent from %d claimed verify orders", live.ID, total)
		}
		if items[0].ID == live.ID {
			break
		}
		query.Offset++
	}
	if x.DrainReadBytes != nil {
		x.DrainReadBytes()
		items, _, err := st.ListLiveWorkOrderPage(ctx, query)
		requireOK(t, err)
		if len(items) != 1 || items[0].ID != live.ID || snapshotBytes(t, items) != 0 {
			t.Fatalf("snapshot page=%+v", items)
		}
		if n := x.DrainReadBytes()["ListLiveWorkOrderPage"]; n >= foldGovernanceBytes {
			t.Fatalf("page read %d snapshot bytes", n)
		}
	}
	if x.DrainReadRows != nil {
		x.DrainReadRows()
		_, _, err := st.ListLiveWorkOrderPage(ctx, query)
		requireOK(t, err)
		if n := x.DrainReadRows()["ListLiveWorkOrderPage"]; n > 4 {
			t.Fatalf("page read %d rows", n)
		}
	}
	pending := newVerificationFixture(t, x, true)
	sealed := sealedVerifyFixture(t, x)
	taskIDs := []string{live.TaskID, completed.TaskID, foreign.TaskID, pending.access.TaskID, sealed.access.TaskID}

	full, err := st.ListWorkOrders(ctx)
	requireOK(t, err)
	if seeded := snapshotBytes(t, ordersOfTasks(full, live.TaskID, completed.TaskID, foreign.TaskID)); seeded < 3*foldGovernanceBytes {
		t.Fatalf("full read decoded %d snapshot bytes of the three pinned orders, want at least %d", seeded, 3*foldGovernanceBytes)
	}
	for _, id := range []string{pending.access.TaskID, sealed.access.TaskID} {
		if snapshotBytes(t, ordersOfTasks(full, id)) == 0 {
			t.Fatalf("full read decoded no served-requirement snapshot for verification task %s", id)
		}
	}

	listed, err := st.ListLiveWorkOrders(ctx)
	requireOK(t, err)
	if n := snapshotBytes(t, listed); n != 0 {
		t.Fatalf("ListLiveWorkOrders decoded %d snapshot bytes, want 0", n)
	}
	wantLive := liveQueueOrder(ordersOfTasks(full, taskIDs...))
	requireSameOrders(t, "ListLiveWorkOrders", ordersOfTasks(listed, taskIDs...), withoutSnapshots(wantLive))

	for _, id := range taskIDs {
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		scoped, err := st.ListWorkOrdersForTasks(ctx, []string{id})
		requireOK(t, err)
		if n := snapshotBytes(t, scoped); n != 0 {
			t.Fatalf("ListWorkOrdersForTasks(%s) decoded %d snapshot bytes, want 0", id, n)
		}
		if len(ordersOfTasks(scoped, id)) != len(scoped) || len(scoped) == 0 {
			t.Fatalf("ListWorkOrdersForTasks(%s) returned %d rows, %d of them the task's", id, len(scoped), len(ordersOfTasks(scoped, id)))
		}
		requireSameOrders(t, "ListWorkOrdersForTasks("+id+")", scoped, withoutSnapshots(ordersOfTasks(full, id)))

		stored, err := st.ListTaskWorkOrdersStored(ctx, id)
		requireOK(t, err)
		if n := snapshotBytes(t, stored); n != 0 {
			t.Fatalf("ListTaskWorkOrdersStored(%s) decoded %d snapshot bytes, want 0", id, n)
		}
		want := ordersOfTasks(full, id)
		if len(stored) != len(want) {
			t.Fatalf("ListTaskWorkOrdersStored(%s) returned %d rows, want the task's %d", id, len(stored), len(want))
		}
		for i := range stored {
			got, wanted := stored[i], want[i]
			if got.TaskID != id || got.ID != wanted.ID || got.Stage != wanted.Stage || got.State != wanted.State || got.HeadSHA != wanted.HeadSHA ||
				got.VerificationContextID != wanted.VerificationContextID || got.AttemptID != wanted.AttemptID || got.SessionID != wanted.SessionID ||
				got.ReasonCode != wanted.ReasonCode || got.ReviewRound != wanted.ReviewRound || !got.CreatedAt.Equal(wanted.CreatedAt) ||
				!got.LeaseExpiresAt.Equal(wanted.LeaseExpiresAt) || !got.ExecutionDeadline.Equal(wanted.ExecutionDeadline) {
				t.Fatalf("ListTaskWorkOrdersStored(%s)[%d] fold fields differ:\ngot  %+v\nwant %+v", id, i, got, wanted)
			}
		}

		// Readiness folds the same answer from the task-scoped read as from
		// the workspace read the dispatcher used before.
		if scopedReady, workspaceReady := core.VerifyReviewReady(task, scoped), core.VerifyReviewReady(task, full); scopedReady != workspaceReady {
			t.Fatalf("VerifyReviewReady(%s) over the task read=%v, over the workspace read=%v", id, scopedReady, workspaceReady)
		}
	}
	readiness := func(id string) bool {
		t.Helper()
		task, err := st.GetTask(ctx, id)
		requireOK(t, err)
		orders, err := st.ListWorkOrdersForTasks(ctx, []string{id})
		requireOK(t, err)
		return core.VerifyReviewReady(task, orders)
	}
	if readiness(pending.access.TaskID) || readiness(completed.TaskID) || !readiness(sealed.access.TaskID) {
		t.Fatalf("readiness pending=%v completed-unsealed=%v sealed=%v, want false false true", readiness(pending.access.TaskID), readiness(completed.TaskID), readiness(sealed.access.TaskID))
	}

	pair, err := st.ListWorkOrdersForTasks(ctx, []string{live.TaskID, sealed.access.TaskID})
	requireOK(t, err)
	if len(ordersOfTasks(pair, live.TaskID, sealed.access.TaskID)) != len(pair) || snapshotBytes(t, pair) != 0 {
		t.Fatalf("ListWorkOrdersForTasks of two tasks returned other tasks' rows or snapshots: %d rows", len(pair))
	}
	requireSameOrders(t, "ListWorkOrdersForTasks(pair)", pair, withoutSnapshots(ordersOfTasks(full, live.TaskID, sealed.access.TaskID)))

	// The projected per-task read carries no pin body; the explicit snapshot
	// read keeps them for the readers that need them.
	projected, err := st.ListTaskWorkOrders(ctx, live.TaskID)
	requireOK(t, err)
	if n := snapshotBytes(t, projected); n != 0 {
		t.Fatalf("ListTaskWorkOrders decoded %d snapshot bytes, want 0", n)
	}
	kept, err := st.ListTaskWorkOrdersSnapshot(ctx, live.TaskID)
	requireOK(t, err)
	if snapshotBytes(t, kept) < foldGovernanceBytes {
		t.Fatal("ListTaskWorkOrdersSnapshot dropped the pinned snapshots its authority readers need")
	}
	if len(projected) != len(kept) {
		t.Fatalf("ListTaskWorkOrders returned %d orders, the snapshot read %d", len(projected), len(kept))
	}
	for i := range projected {
		if projected[i].ID != kept[i].ID || projected[i].State != kept[i].State || projected[i].GovernanceSnapshotDigest != kept[i].GovernanceSnapshotDigest {
			t.Fatalf("ListTaskWorkOrders order %d = %s/%s/%s, snapshot read %s/%s/%s", i, projected[i].ID, projected[i].State, projected[i].GovernanceSnapshotDigest, kept[i].ID, kept[i].State, kept[i].GovernanceSnapshotDigest)
		}
	}
	if other, err := st.ListWorkOrdersForTasks(store.WithWorkspace(ctx, x.Workspace+"-fold-foreign"), taskIDs); err != nil || len(other) != 0 {
		t.Fatalf("another workspace read %d of the fixture's orders: %v", len(other), err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type identityDeactivator interface {
	DeactivateIdentityUser(context.Context, string) (core.IdentityUser, error)
}

// deactivateUser marks an account inactive through the backend's deactivation
// operation, or through the fixture's hook where the backend has none.
func deactivateUser(t *testing.T, x Fixture, ctx context.Context, userID string) {
	t.Helper()
	if x.DeactivateUser != nil {
		x.DeactivateUser(t, ctx, userID)
		return
	}
	deactivator, ok := x.Backend.(identityDeactivator)
	if !ok {
		t.Fatal("backend cannot deactivate identities and the fixture supplies no hook")
	}
	_, err := deactivator.DeactivateIdentityUser(ctx, userID)
	requireOK(t, err)
}

type fixtureMemberProvisioner interface {
	ProvisionIdentityUser(context.Context, string, string) (core.IdentityUser, error)
	GrantWorkspaceRole(context.Context, string, string, core.WorkspaceRole) (core.MembershipGrant, error)
}

var fixtureEmailUnsafe = regexp.MustCompile(`[^a-z0-9-]+`)

// enrollFixtureOwner gives a fixture an active contributor of workspace and
// returns its user ID. Backends with identity provisioning get a provisioned
// account; the plain memory store gets its membership projection seeded.
func enrollFixtureOwner(ctx context.Context, st store.Store, workspace, name string) (string, error) {
	provisioner, ok := st.(fixtureMemberProvisioner)
	if !ok {
		owner := "owner-" + name
		return owner, store.SetMemoryWorkspaceMember(st, workspace, owner, true)
	}
	local := strings.Trim(fixtureEmailUnsafe.ReplaceAllString(strings.ToLower(workspace+"-"+name), "-"), "-")
	email := local + "@fixture-member.test"
	user, err := provisioner.ProvisionIdentityUser(ctx, email, "Fixture member "+name)
	if err != nil {
		return "", err
	}
	operatorCtx := store.WithCredential(ctx, core.AuthenticatedCredential{ID: "fixture-operator", OwnerUserID: user.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	if _, err := provisioner.GrantWorkspaceRole(operatorCtx, email, workspace, core.WorkspaceRoleContributor); err != nil {
		return "", err
	}
	return user.ID, nil
}

// runWorkOrderEventsNameAuthority proves new claimed and updated events name a
// pinned order's authority without its bodies and keep lifecycle identity,
// while the persisted pin stays complete (req-design-delivery REQ-1; DEC-103).
func runWorkOrderEventsNameAuthority(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	const (
		designBody    = "pinned-design-body-marker"
		decisionBody  = "pinned-decision-statement-marker"
		decisionExtra = "pinned-decision-context-marker"
	)
	governance := core.GovernanceSnapshot{
		Designs:                []core.GovernanceDesignContext{{ID: "component-event-names", Title: "Event names", Category: "component", Version: 3, Content: designBody}},
		Decisions:              []core.Decision{{ID: "DEC-77", Status: core.DecisionConfirmed, Statement: decisionBody, Context: decisionExtra}},
		PendingDesignProposals: []core.PendingSystemDesignProposal{},
	}
	order := newAggregateOrder(t, x, core.StageVerify)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "event-names", ClientToken: "event-names", Lease: time.Hour, ExecutionTimeout: time.Hour, Governance: &governance, Requirements: []core.ServedRequirementContext{}})
	requireOK(t, err)
	stored, err := st.GetWorkOrder(ctx, claimed.ID)
	requireOK(t, err)
	if stored.GovernanceSnapshot == nil || stored.GovernanceSnapshot.Designs[0].Content != designBody || stored.GovernanceSnapshot.Decisions[0].Context != decisionExtra {
		t.Fatalf("the persisted pin lost its bodies: %+v", stored.GovernanceSnapshot)
	}
	checkPayload := func(kind string, payload []byte) {
		t.Helper()
		for _, forbidden := range []string{designBody, decisionBody, decisionExtra, `"governance_snapshot":`, `"served_requirement_snapshot":`} {
			if strings.Contains(string(payload), forbidden) {
				t.Fatalf("%s payload carries %q: %s", kind, forbidden, payload)
			}
		}
		// The order's own decoder is what replay and event consumers use.
		var replayed core.WorkOrder
		if err := json.Unmarshal(payload, &replayed); err != nil {
			t.Fatalf("%s payload does not decode as a work order: %v", kind, err)
		}
		if replayed.ID != claimed.ID || replayed.SessionID != "event-names" || replayed.AttemptID == "" || replayed.GovernanceSnapshotDigest != stored.GovernanceSnapshotDigest {
			t.Fatalf("%s payload lost lifecycle identity: %+v", kind, replayed)
		}
		var fields struct {
			References core.GovernanceReferences `json:"governance_references"`
		}
		if err := json.Unmarshal(payload, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields.References.Designs) != 1 || fields.References.Designs[0].ID != "component-event-names" || fields.References.Designs[0].Title != "Event names" || fields.References.Designs[0].Version != 3 {
			t.Fatalf("%s references=%+v", kind, fields.References.Designs)
		}
		if len(fields.References.Decisions) != 1 || fields.References.Decisions[0].ID != "DEC-77" || fields.References.Decisions[0].Status != core.DecisionConfirmed || fields.References.Decisions[0].Summary != "" {
			t.Fatalf("%s references=%+v", kind, fields.References.Decisions)
		}
	}
	events, err := st.ListEvents(ctx, claimed.TaskID)
	requireOK(t, err)
	seen := 0
	for _, event := range events {
		if event.Kind == "work_order.claimed" {
			checkPayload(event.Kind, event.Payload)
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("claimed events=%d", seen)
	}
	// A real update persists the event the live path writes.
	updated := stored
	updated.Progress = "naming authority"
	requireOK(t, UpdateWorkOrder(ctx, st, updated))
	events, err = st.ListEvents(ctx, claimed.TaskID)
	requireOK(t, err)
	seen = 0
	for _, event := range events {
		if event.Kind == "work_order.updated" {
			checkPayload(event.Kind, event.Payload)
			seen++
		}
	}
	if seen == 0 {
		t.Fatal("the update persisted no work_order.updated event")
	}
	// A claim that saves a decision list writes the same event as one that
	// saves none: its references name the whole pin, listed or left out, and no
	// new key appears.
	const golden = `{"decisions":[{"id":"DEC-77","status":"confirmed"},{"id":"DEC-78","status":"superseded","superseded_by":"DEC-77"}],"designs":[{"id":"component-event-names","title":"Event names","version":3}]}`
	pair := governance
	pair.Decisions = append(append([]core.Decision{}, governance.Decisions...), core.Decision{ID: "DEC-78", Status: core.DecisionSuperseded, SupersededBy: "DEC-77", Statement: decisionBody})
	var plainKeys []string
	for _, c := range []struct {
		name     string
		delivery *core.ClaimDeliveryInputs
		selected []string
	}{
		{"no saved list", nil, nil},
		{"every decision cited", &core.ClaimDeliveryInputs{Body: "DEC-77 DEC-78", Repository: "conveyor"}, []string{"DEC-77", "DEC-78"}},
		{"no decision cited", &core.ClaimDeliveryInputs{Body: "Nothing.", Repository: "conveyor"}, []string{}},
	} {
		order := newAggregateOrder(t, x, core.StageVerify)
		session := "event-list-" + order.ID
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour, Governance: &pair, Requirements: []core.ServedRequirementContext{}, Delivery: c.delivery})
		requireOK(t, err)
		if c.delivery != nil && !reflect.DeepEqual(claimed.PreparedDelivery.SelectedIDs, c.selected) {
			t.Fatalf("%s selected %v, want %v", c.name, claimed.PreparedDelivery.SelectedIDs, c.selected)
		}
		unprepared := claimed
		unprepared.PreparedDelivery = nil
		if got, want := string(store.WorkOrderEventPayload(claimed)), string(store.WorkOrderEventPayload(unprepared)); got != want {
			t.Fatalf("%s changes the event bytes:\n%s\nwant\n%s", c.name, got, want)
		}
		events, err := st.ListEvents(ctx, claimed.TaskID)
		requireOK(t, err)
		index := slices.IndexFunc(events, func(event core.Event) bool { return event.Kind == "work_order.claimed" })
		if index < 0 {
			t.Fatalf("%s recorded no claim event", c.name)
		}
		// Decoding into maps orders the keys, because a database can store the
		// payload in its own key order.
		var fields map[string]any
		requireOK(t, json.Unmarshal(events[index].Payload, &fields))
		if got := string(core.JSONPayload(fields["governance_references"])); got != golden {
			t.Fatalf("%s event references = %s, want %s", c.name, got, golden)
		}
		keys := slices.Sorted(maps.Keys(fields))
		if c.delivery == nil {
			plainKeys = keys
		} else if !slices.Equal(keys, plainKeys) {
			t.Fatalf("%s event keys = %v, want %v", c.name, keys, plainKeys)
		}
	}
	// A snapshot-free order still names its pin by digest.
	withoutSnapshot := stored
	withoutSnapshot.GovernanceSnapshot = nil
	bare := store.WorkOrderEventPayload(withoutSnapshot)
	if strings.Contains(string(bare), "governance_references") || !strings.Contains(string(bare), stored.GovernanceSnapshotDigest) {
		t.Fatalf("snapshot-free payload=%s", bare)
	}
}

func runGovernanceSnapshotDedup(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	governance := core.GovernanceSnapshot{
		Designs:                []core.GovernanceDesignContext{{ID: "component-snapshot-dedup", Title: "Dedup", Category: "component", Version: 1, Content: "shared-governance-body"}},
		Decisions:              []core.Decision{},
		PendingDesignProposals: []core.PendingSystemDesignProposal{},
	}
	first := newAggregateOrder(t, x, core.StageVerify)
	second := newAggregateOrder(t, x, core.StageVerify)
	claimed1, err := ClaimWorkOrder(ctx, st, first.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "dedup-1", ClientToken: "dedup-1", Lease: time.Hour, ExecutionTimeout: time.Hour, Governance: &governance})
	requireOK(t, err)
	claimed2, err := ClaimWorkOrder(ctx, st, second.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "dedup-2", ClientToken: "dedup-2", Lease: time.Hour, ExecutionTimeout: time.Hour, Governance: &governance})
	requireOK(t, err)
	got1, err := st.GetWorkOrder(ctx, claimed1.ID)
	requireOK(t, err)
	got2, err := st.GetWorkOrder(ctx, claimed2.ID)
	requireOK(t, err)
	if got1.GovernanceSnapshotDigest == "" || got1.GovernanceSnapshotDigest != got2.GovernanceSnapshotDigest {
		t.Fatalf("digests %q %q", got1.GovernanceSnapshotDigest, got2.GovernanceSnapshotDigest)
	}
	if got1.GovernanceSnapshot == nil || got2.GovernanceSnapshot == nil || got1.GovernanceSnapshot.Designs[0].Content != "shared-governance-body" || got2.GovernanceSnapshot.Designs[0].Content != got1.GovernanceSnapshot.Designs[0].Content {
		t.Fatalf("orders lost shared snapshot: %+v %+v", got1.GovernanceSnapshot, got2.GovernanceSnapshot)
	}
	events, err := st.ListEvents(ctx, claimed1.TaskID)
	requireOK(t, err)
	found := false
	for _, event := range events {
		if event.Kind != "work_order.claimed" {
			continue
		}
		found = true
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["governance_snapshot"]; ok {
			t.Fatalf("claim event embedded snapshot: %s", event.Payload)
		}
		if digest, _ := payload["governance_snapshot_digest"].(string); digest == "" {
			t.Fatalf("claim event missing digest: %s", event.Payload)
		}
	}
	if !found {
		t.Fatal("missing work_order.claimed event")
	}
}

// plainReleaseAct is one automatic act of the order clock on one order: a
// recovery with its number, or the exhaustion stop with its count and last
// failure text.
type plainReleaseAct struct {
	kind        string
	actorID     string
	number      int
	count       int
	lastFailure string
}

// automaticOrderActs reads the order clock's audited acts on one order from
// the task history.
func automaticOrderActs(t *testing.T, x Fixture, order core.WorkOrder) []plainReleaseAct {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, order.TaskID)
	requireOK(t, err)
	var acts []plainReleaseAct
	for _, event := range events {
		var payload struct {
			WorkOrderID    string `json:"work_order_id"`
			Automatic      bool   `json:"automatic"`
			RecoveryNumber int    `json:"recovery_number"`
			RecoveryCount  int    `json:"recovery_count"`
			LastFailure    string `json:"last_failure_message"`
		}
		switch event.Kind {
		case "work_order.recovered", "work_order.redispatched", "work_order.recovery_exhausted":
		default:
			continue
		}
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if payload.WorkOrderID != order.ID || event.Kind != "work_order.recovery_exhausted" && !payload.Automatic {
			continue
		}
		acts = append(acts, plainReleaseAct{kind: event.Kind, actorID: event.ActorID, number: payload.RecoveryNumber, count: payload.RecoveryCount, lastFailure: payload.LastFailure})
	}
	return acts
}

// runPlainReleaseRecovery proves on every backend that the order clock
// recovers an order an agent released with no decision request: discovery
// finds it, the first tick schedules the backoff without counting, no
// session claims it before the recovery, the recovery is audited once and
// counted, and the third release in the window stops with
// automatic_recovery_exhausted and the agent's release reason. An operator
// recovery ends the wait and resets the ledger, a rolled window counts from
// zero, a bound of zero disables the clock, and a checkpoint release or a
// released review seat stays out (req-bounded-automatic-recovery AC-1.1 to
// AC-1.6, AC-2.2, AC-2.4, AC-5.1; feature-stops-clear-themselves change 1;
// component-review invariant 29; DEC-185(1)).
func runPlainReleaseRecovery(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	sessions := 0
	claim := func(order core.WorkOrder) (core.WorkOrder, error) {
		sessions++
		session := fmt.Sprintf("plain-release-%d-%s", sessions, order.ID)
		return ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
	}
	release := func(t *testing.T, order core.WorkOrder, reason string, checkpoint *core.WorkOrderCheckpoint) core.WorkOrder {
		t.Helper()
		claimed, err := claim(order)
		requireOK(t, err)
		released, err := ReleaseWorkerClaim(ctx, st, order.ID, claimed.ClaimantID, core.WorkOrderRelease{SessionID: claimed.SessionID, Reason: reason, Checkpoint: checkpoint,
			Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
		requireOK(t, err)
		stored := storedOrder(t, x, order)
		if stored.State != core.WorkOrderQueued || !stored.RetrySuppressed || stored.LastAttemptOutcome != core.WorkOrderOutcomeReleased || stored.LastAttemptID != claimed.AttemptID || released.Claimable {
			t.Fatalf("release of %s stored %s suppressed=%v outcome=%q attempt=%q claimable=%v, want a queued suppressed release of attempt %q",
				order.ID, stored.State, stored.RetrySuppressed, stored.LastAttemptOutcome, stored.LastAttemptID, released.Claimable, claimed.AttemptID)
		}
		return stored
	}
	refuseClaim := func(t *testing.T, order core.WorkOrder, label string) {
		t.Helper()
		if _, err := claim(order); err == nil {
			t.Fatalf("%s: a session claimed order %s before its recovery", label, order.ID)
		}
		if stored := storedOrder(t, x, order); stored.State != core.WorkOrderQueued || stored.SessionID != "" {
			t.Fatalf("%s: refused claim changed order %s to %s session %q", label, order.ID, stored.State, stored.SessionID)
		}
	}
	discovered := func(t *testing.T, taskID string, at time.Time) bool {
		t.Helper()
		ids, err := st.ListElapsedWorkOrderTaskIDs(ctx, at)
		requireOK(t, err)
		return slices.Contains(ids, taskID)
	}
	requireActs := func(t *testing.T, order core.WorkOrder, numbers ...int) []plainReleaseAct {
		t.Helper()
		acts := automaticOrderActs(t, x, order)
		var recoveries []plainReleaseAct
		for _, act := range acts {
			if act.kind != "work_order.recovery_exhausted" {
				recoveries = append(recoveries, act)
			}
		}
		if len(recoveries) != len(numbers) {
			t.Fatalf("automatic recoveries of %s = %+v, want numbers %v", order.ID, recoveries, numbers)
		}
		for i, number := range numbers {
			if recoveries[i].number != number || recoveries[i].actorID != store.SystemActor("queue:"+order.JobID).ID {
				t.Fatalf("automatic recovery %d of %s = %+v, want number %d by the system", i, order.ID, recoveries[i], number)
			}
		}
		return acts
	}
	start := func() time.Time { return time.Now().UTC().Add(time.Minute).Truncate(time.Second) }

	t.Run("RecoveredAfterBackoffCountedAndExhausted", func(t *testing.T) {
		order := newAggregateOrder(t, x)
		taskBefore, err := st.GetTask(ctx, order.TaskID)
		requireOK(t, err)
		first := release(t, order, "model at capacity", nil)
		refuseClaim(t, order, "before the first tick")

		t0 := start()
		if !discovered(t, order.TaskID, t0) {
			t.Fatal("discovery missed the plain release")
		}
		tickTask(t, x, order.TaskID, t0)
		scheduled := storedOrder(t, x, order)
		if !scheduled.NextAutomaticRecoveryAt.Equal(t0.Add(time.Minute)) || scheduled.AutomaticRecoveryCount != 0 || !scheduled.RetrySuppressed ||
			scheduled.State != core.WorkOrderQueued || scheduled.LastAttemptID != first.LastAttemptID {
			t.Fatalf("first tick stored next=%s count=%d suppressed=%v state=%s attempt=%q, want one minute of backoff and no count",
				scheduled.NextAutomaticRecoveryAt, scheduled.AutomaticRecoveryCount, scheduled.RetrySuppressed, scheduled.State, scheduled.LastAttemptID)
		}
		requireActs(t, order)
		refuseClaim(t, order, "while the recovery waits")

		early := t0.Add(30 * time.Second)
		if discovered(t, order.TaskID, early) {
			t.Fatal("discovery selected the order before its recovery time")
		}
		if acted := tickTask(t, x, order.TaskID, early); acted != 0 {
			t.Fatalf("an early tick acted %d times", acted)
		}
		if got := storedOrder(t, x, order); !got.NextAutomaticRecoveryAt.Equal(scheduled.NextAutomaticRecoveryAt) || !got.RetrySuppressed {
			t.Fatalf("an early tick changed the schedule to %s suppressed=%v", got.NextAutomaticRecoveryAt, got.RetrySuppressed)
		}

		r1 := scheduled.NextAutomaticRecoveryAt
		if !discovered(t, order.TaskID, r1) {
			t.Fatal("discovery missed the due recovery")
		}
		if acted := tickTask(t, x, order.TaskID, r1); acted != 1 {
			t.Fatalf("the due tick acted %d times, want 1", acted)
		}
		recovered := storedOrder(t, x, order)
		if recovered.State != core.WorkOrderQueued || recovered.RetrySuppressed || recovered.RetrySuppressionReason != "" || recovered.LastAttemptOutcome != "" ||
			!recovered.NextAutomaticRecoveryAt.IsZero() || recovered.AutomaticRecoveryCount != 1 || !recovered.AutomaticRecoveryWindowStartedAt.Equal(r1) ||
			!recovered.QueueEnteredAt.Equal(r1) || recovered.Stage != order.Stage || recovered.HeadSHA != order.HeadSHA || recovered.OperatorDirection != first.OperatorDirection {
			t.Fatalf("recovered order = %+v, want it queued at the tail, claimable, counted once, and unchanged in stage, head, and direction", recovered)
		}
		taskAfter, err := st.GetTask(ctx, order.TaskID)
		requireOK(t, err)
		if taskAfter.State != taskBefore.State || taskAfter.NextStage != taskBefore.NextStage || taskAfter.PolicyVersion != taskBefore.PolicyVersion ||
			!reflect.DeepEqual(taskAfter.SetupContract, taskBefore.SetupContract) {
			t.Fatalf("recovery changed the task: %s/%s policy %d, want %s/%s policy %d", taskAfter.State, taskAfter.NextStage, taskAfter.PolicyVersion, taskBefore.State, taskBefore.NextStage, taskBefore.PolicyVersion)
		}
		if acted := tickTask(t, x, order.TaskID, r1.Add(time.Second)); acted != 0 {
			t.Fatalf("a repeated tick acted %d times", acted)
		}
		requireActs(t, order, 1)

		release(t, order, "model at capacity again", nil)
		t1 := r1.Add(2 * time.Minute)
		tickTask(t, x, order.TaskID, t1)
		second := storedOrder(t, x, order)
		if !second.NextAutomaticRecoveryAt.Equal(t1.Add(5*time.Minute)) || second.AutomaticRecoveryCount != 1 {
			t.Fatalf("second schedule next=%s count=%d, want five minutes of backoff and count 1", second.NextAutomaticRecoveryAt, second.AutomaticRecoveryCount)
		}
		refuseClaim(t, order, "while the second recovery waits")
		if acted := tickTask(t, x, order.TaskID, second.NextAutomaticRecoveryAt); acted != 1 {
			t.Fatalf("the second due tick acted %d times, want 1", acted)
		}
		if got := storedOrder(t, x, order); got.AutomaticRecoveryCount != 2 || !got.AutomaticRecoveryWindowStartedAt.Equal(r1) || got.RetrySuppressed {
			t.Fatalf("second recovery count=%d window=%s suppressed=%v, want count 2 in the first window", got.AutomaticRecoveryCount, got.AutomaticRecoveryWindowStartedAt, got.RetrySuppressed)
		}
		requireActs(t, order, 1, 2)

		release(t, order, "the build cache is full", nil)
		t2 := t1.Add(10 * time.Minute)
		if !discovered(t, order.TaskID, t2) {
			t.Fatal("discovery missed the third release")
		}
		tickTask(t, x, order.TaskID, t2)
		exhausted := storedOrder(t, x, order)
		if !exhausted.RetrySuppressed || exhausted.RetrySuppressionReason != core.AutomaticRecoveryExhaustedReason || exhausted.LastFailureMessage != "the build cache is full" ||
			exhausted.AutomaticRecoveryCount != 2 || !exhausted.NextAutomaticRecoveryAt.IsZero() || exhausted.State != core.WorkOrderQueued {
			t.Fatalf("third release stored %+v, want the exhaustion stop with the agent's release reason", exhausted)
		}
		acts := requireActs(t, order, 1, 2)
		last := acts[len(acts)-1]
		if last.kind != "work_order.recovery_exhausted" || last.count != 2 || last.lastFailure != "the build cache is full" || last.actorID != store.SystemActor("queue:"+order.JobID).ID {
			t.Fatalf("exhaustion act = %+v, want count 2 and the release reason by the system", last)
		}
		refuseClaim(t, order, "after exhaustion")
		later := t2.Add(time.Hour)
		if discovered(t, order.TaskID, later) {
			t.Fatal("discovery selected an exhausted order")
		}
		if acted := tickTask(t, x, order.TaskID, later); acted != 0 {
			t.Fatalf("a tick after exhaustion acted %d times", acted)
		}
		if got := automaticOrderActs(t, x, order); len(got) != len(acts) {
			t.Fatalf("a tick after exhaustion recorded %+v", got[len(acts):])
		}

		reset, err := RecoverWorkOrder(ctx, st, order.ID, "operator-recover-"+order.ID, time.Hour)
		requireOK(t, err)
		if reset.RetrySuppressed || reset.AutomaticRecoveryCount != 0 || !reset.AutomaticRecoveryWindowStartedAt.IsZero() || !reset.NextAutomaticRecoveryAt.IsZero() {
			t.Fatalf("operator recovery = %+v, want a reset ledger", reset)
		}
		if _, err = claim(order); err != nil {
			t.Fatalf("claim after the operator recovery: %v", err)
		}
	})

	t.Run("OperatorRecoveryEndsTheWait", func(t *testing.T) {
		order := newAggregateOrder(t, x)
		release(t, order, "model at capacity", nil)
		t0 := start()
		tickTask(t, x, order.TaskID, t0)
		scheduled := storedOrder(t, x, order)
		if scheduled.NextAutomaticRecoveryAt.IsZero() {
			t.Fatal("the first tick did not schedule the recovery")
		}
		recovered, err := RecoverWorkOrder(ctx, st, order.ID, "operator-early-"+order.ID, time.Hour)
		requireOK(t, err)
		if recovered.RetrySuppressed || !recovered.NextAutomaticRecoveryAt.IsZero() || recovered.AutomaticRecoveryCount != 0 {
			t.Fatalf("operator recovery = %+v, want the wait ended and the ledger reset", recovered)
		}
		claimed, err := claim(order)
		requireOK(t, err)
		if acted := tickTask(t, x, order.TaskID, scheduled.NextAutomaticRecoveryAt); acted != 0 {
			t.Fatalf("the old schedule acted %d times on a live claim", acted)
		}
		if got := storedOrder(t, x, order); got.State != core.WorkOrderClaimed || got.AttemptID != claimed.AttemptID {
			t.Fatalf("the clock touched the live claim: %s attempt %q", got.State, got.AttemptID)
		}
		requireActs(t, order)
	})

	t.Run("WindowRollover", func(t *testing.T) {
		order := newAggregateOrder(t, x)
		release(t, order, "first", nil)
		t0 := start()
		tickTask(t, x, order.TaskID, t0)
		r1 := t0.Add(time.Minute)
		tickTask(t, x, order.TaskID, r1)
		release(t, order, "second", nil)
		tickTask(t, x, order.TaskID, r1.Add(time.Minute))
		tickTask(t, x, order.TaskID, r1.Add(6*time.Minute))
		release(t, order, "third", nil)
		rolled := r1.Add(config.DefaultRecoveryWindow + time.Minute)
		tickTask(t, x, order.TaskID, rolled)
		got := storedOrder(t, x, order)
		if got.RetrySuppressionReason != "" || !got.NextAutomaticRecoveryAt.Equal(rolled.Add(time.Minute)) || got.AutomaticRecoveryCount != 0 {
			t.Fatalf("after the window rolled: reason %q next %s count %d, want a first recovery scheduled in a new window", got.RetrySuppressionReason, got.NextAutomaticRecoveryAt, got.AutomaticRecoveryCount)
		}
		requireActs(t, order, 1, 2)
	})

	t.Run("DisabledRecovery", func(t *testing.T) {
		restore := setAutomaticRecoveryBound(t, st, ctx, 0)
		defer restore()
		order := newAggregateOrder(t, x)
		release(t, order, "model at capacity", nil)
		at := start().Add(time.Hour)
		if discovered(t, order.TaskID, at) {
			t.Fatal("discovery selected a plain release with recovery disabled")
		}
		if acted := tickTask(t, x, order.TaskID, at); acted != 0 {
			t.Fatalf("a disabled clock acted %d times", acted)
		}
		if got := storedOrder(t, x, order); !got.NextAutomaticRecoveryAt.IsZero() || !got.RetrySuppressed {
			t.Fatalf("a disabled clock scheduled %s suppressed=%v", got.NextAutomaticRecoveryAt, got.RetrySuppressed)
		}
		requireActs(t, order)
	})

	t.Run("ExcludedReleasesStayWithTheOperator", func(t *testing.T) {
		checkpoint := release(t, newAggregateOrder(t, x), core.WorkOrderReleaseReasonOperatorCheckpointReached, &core.WorkOrderCheckpoint{DecisionRequest: "Which schema applies?"})
		_, seats := ffRound(t, x, 1, false)
		seat := release(t, seats[0], "model at capacity", nil)
		for _, excluded := range []struct {
			name  string
			order core.WorkOrder
		}{{"checkpoint release", checkpoint}, {"released review seat", seat}} {
			t.Run(excluded.name, func(t *testing.T) {
				task, err := st.GetTask(ctx, excluded.order.TaskID)
				requireOK(t, err)
				if task.State != core.TaskRunning {
					t.Fatalf("task %s is %s, want running so only the exclusion holds the order", task.ID, task.State)
				}
				for _, at := range []time.Time{start(), start().Add(time.Hour)} {
					if discovered(t, excluded.order.TaskID, at) {
						t.Fatalf("discovery selected the %s", excluded.name)
					}
					if acted := tickTask(t, x, excluded.order.TaskID, at); acted != 0 {
						t.Fatalf("the clock acted %d times on the %s", acted, excluded.name)
					}
				}
				got := storedOrder(t, x, excluded.order)
				if !got.NextAutomaticRecoveryAt.IsZero() || got.AutomaticRecoveryCount != 0 || got.LastAttemptID != excluded.order.LastAttemptID ||
					got.LastAttemptOutcome != core.WorkOrderOutcomeReleased || !got.RetrySuppressed {
					t.Fatalf("the clock changed the %s: %+v", excluded.name, got)
				}
				requireActs(t, excluded.order)
			})
		}
	})
}
