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
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func runAdvisoryPolish(t *testing.T, x Fixture) {
	ctx, st := x.Context, x.Backend

	task := core.Task{
		ID:            "advisory-polish-st",
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		Title:         "Advisory polish conformance",
		Branch:        "conveyor/advisory-polish-st",
		BaseBranch:    "main",
		PolicyVersion: 1,
		State:         core.TaskRunning,
		NextStage:     core.StageReview,
		CreatedAt:     time.Now().UTC(),
		SetupContract: config.PolicyContract{
			MaxBounces:               3,
			AdvisoryPolishSkipReview: true,
			AdvisoryPolishMaxLines:   120,
			Review:                   config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		},
	}
	requireOK(t, st.CreateTask(ctx, task))

	job := core.Job{ID: "ap-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, job))
	order := core.WorkOrder{
		ID: "ap-review-r1-s1", TaskID: task.ID, JobID: job.ID, Stage: core.StageReview,
		ReviewRound: 1, ReviewSeat: 1, BaselineSHA: "base-sha", HeadSHA: "head-1",
	}
	requireOK(t, For(st).CreateWorkOrder(ctx, order))
	claimed, err := For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "ap-sess-1",
		ClientToken: "ap-tok-1", OwnerUserID: "usr-ap", Agent: "codex", Model: "reviewer", Lease: time.Minute,
	})
	requireOK(t, err)

	decision := core.ReviewDecision{
		TaskID: task.ID, JobID: job.ID, ReviewWorkOrderID: order.ID, ClaimSession: claimed.SessionID,
		ReviewRound: 1, ReviewSeat: 1, Verdict: "approve", ReasonCode: "approved",
		Summary: "Approved with p3 nit", ReviewedCommitSHA: "head-1", BaselineSHA: "base-sha", HeadSHA: "head-1",
		MaxBounces: 3, PolicyVersion: 1,
		Findings: []core.ReviewFinding{{
			Severity:     core.FindingSeverityP3,
			Location:     "internal/a.go:12",
			Problem:      "minor nit",
			RequestedFix: "simplify",
		}},
	}
	requireOK(t, For(st).AcceptReviewDecision(ctx, decision))

	got, err := st.GetTask(ctx, task.ID)
	requireOK(t, err)
	if !got.PolishPending || got.State != core.TaskQueued || got.NextStage != core.StageImplement || got.PolishBaselineSHA != "head-1" || got.PolishRound != 1 {
		t.Fatalf("unexpected task after polish offer: %+v", got)
	}

	implJob := core.Job{ID: "ap-impl-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, implJob))
	implOrder := core.WorkOrder{
		ID: "ap-impl-wo-1", TaskID: task.ID, JobID: implJob.ID, Stage: core.StageImplement,
		ReasonCode: core.WorkOrderReasonAdvisoryPolish, BaselineSHA: "head-1", HeadSHA: "head-1",
	}
	requireOK(t, For(st).CreateWorkOrder(ctx, implOrder))
	_, err = For(st).ClaimWorkOrder(ctx, implOrder.ID, core.WorkOrderClaim{
		ClaimantID: core.TaskRunClaimantID("implementer"), SessionID: "ap-impl-sess-1",
		ClientToken: "ap-impl-tok-1", OwnerUserID: "usr-ap", Agent: "codex", Model: "implementer", Lease: time.Minute,
	})
	requireOK(t, err)

	// Verify CompleteAdvisoryPolishSubmissionCommand (verifyStage=false -> approved)
	fastClosed, err := For(st).CompleteAdvisoryPolishSubmission(ctx, task.ID, "ap-impl-1", "head-2", false)
	requireOK(t, err)
	if fastClosed.State != core.TaskApproved || fastClosed.ApprovedHeadSHA != "head-2" || fastClosed.PolishPending || fastClosed.PolishFastCloseActive {
		t.Fatalf("unexpected task after fast-close: %+v", fastClosed)
	}

	// Verify ClearAdvisoryPolishExemptionCommand sets durable fallback flag
	task2 := core.Task{
		ID:            "advisory-polish-st-2",
		Workspace:     x.Workspace,
		Repo:          "conveyor",
		Title:         "Advisory polish fallback",
		Branch:        "conveyor/advisory-polish-st-2",
		BaseBranch:    "main",
		PolicyVersion: 1,
		State:         core.TaskRunning,
		NextStage:     core.StageImplement,
		CreatedAt:     time.Now().UTC(),
		SetupContract: config.PolicyContract{MaxBounces: 3, AdvisoryPolishSkipReview: true, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}},
	}
	requireOK(t, st.CreateTask(ctx, task2))
	implJob2 := core.Job{ID: "ap-impl-2", TaskID: task2.ID, Stage: core.StageImplement, State: core.JobRunning}
	requireOK(t, st.CreateJob(ctx, implJob2))
	cleared, err := For(st).ClearAdvisoryPolishExemption(ctx, task2.ID, "ap-impl-2", "head-3", "out_of_scope_path", core.StageReview)
	requireOK(t, err)
	if !cleared.PolishFallbackDelta || cleared.PolishFastCloseActive || cleared.NextStage != core.StageReview {
		t.Fatalf("unexpected task after exemption clear: %+v", cleared)
	}

	events, err := st.ListEvents(ctx, task2.ID)
	requireOK(t, err)
	foundCleared := false
	for _, ev := range events {
		if ev.Kind == "review.advisory_polish_exemption_cleared" {
			foundCleared = true
		}
	}
	if !foundCleared {
		t.Fatalf("expected review.advisory_polish_exemption_cleared event, got %+v", events)
	}

	t.Run("FailedPolish", func(t *testing.T) { runFailedPolish(t, x) })
}

const (
	polishFailureText   = "The polished commit fails its check."
	polishFailureDetail = "The helper returns the old value."
)

// polishRun is one task whose first round approved approvedHead with an
// advisory finding and whose polish pass submitted polishedHead.
type polishRun struct {
	x            Fixture
	t            *testing.T
	taskID       string
	approvedHead string
	polishedHead string
	// approved holds the context the first round cited, and verify the claimed
	// verify order of the polished commit with its open context.
	approved string
	verify   verificationFixture
}

type polishRunOptions struct {
	seats  int
	setup  func(*core.Task)
	legacy bool
	// sameHead submits the approved commit again, so the polished commit has an
	// earlier success of its own.
	sameHead bool
}

func polishPolicy(seats int) config.PolicyContract {
	return config.PolicyContract{
		VerifyStage: true, MaxBounces: 3, AdvisoryPolishSkipReview: true, AdvisoryPolishMaxLines: 120,
		Review:        config.ReviewPanel{Seats: make([]config.ReviewSeat, seats)},
		StageTimeouts: config.PolicyStageTimeouts{Implement: "1h", Verify: "1h", Review: "1h"},
	}
}

// newPolishRun drives a task through real claims, seals and verdicts to the
// verify claim of its polished commit. A legacy run stores the verify order
// before the polish pass is active, so the order carries no route of its own,
// like one that was open at an upgrade.
func newPolishRun(t *testing.T, x Fixture, options polishRunOptions) *polishRun {
	t.Helper()
	if options.seats == 0 {
		options.seats = 1
	}
	st, ctx := x.Backend, x.Context
	first := sealedVerifyFixtureTask(t, x, func(task *core.Task) {
		task.PolicyVersion = 1
		task.SetupContract = polishPolicy(options.seats)
		if options.setup != nil {
			options.setup(task)
		}
	})
	r := &polishRun{x: x, t: t, taskID: first.access.TaskID, approvedHead: first.revisions[0].SHA, polishedHead: strings.Repeat("b", 40), approved: first.contextID}
	if options.sameHead {
		r.polishedHead = r.approvedHead
	}
	r.recordSubmission(strings.Repeat("0", 40), r.approvedHead, store.ReviewScopeFull, strings.Repeat("0", 40))
	jobs, orders := seatMembers(r.taskID, 1, options.seats)
	for i := range orders {
		orders[i].HeadSHA, orders[i].BaselineSHA = r.approvedHead, ""
	}
	requireOK(t, CreateReviewRound(ctx, st, r.taskID, jobs, orders))
	for i, order := range orders {
		seat := r.claimSeat(order.ID)
		decision := r.verdict(seat, "approve", r.approved)
		if i == 0 {
			decision.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP3, Location: "internal/a.go:12", Problem: "minor nit", RequestedFix: "simplify"}}
		}
		requireOK(t, r.decide(decision))
	}
	if task := r.task(); !task.PolishPending || task.NextStage != core.StageImplement || task.PolishBaselineSHA != r.approvedHead {
		t.Fatalf("round 1 offered no polish pass: %+v", task)
	}
	now := time.Now().UTC()
	job := core.Job{ID: r.taskID + "-implement-1", TaskID: r.taskID, Stage: core.StageImplement, State: core.JobPending}
	_, err := CreateStageWorkOrder(ctx, st, job, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: r.taskID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		ReasonCode: core.WorkOrderReasonAdvisoryPolish, BaselineSHA: r.approvedHead, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now})
	requireOK(t, err)
	polish, err := ClaimWorkOrder(ctx, st, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("implementer"), SessionID: "polish-implementer", ClientToken: "polish-implementer-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	r.recordSubmission(strings.Repeat("0", 40), r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
	polish.State, polish.HeadSHA = core.WorkOrderSubmitted, r.polishedHead
	requireOK(t, UpdateWorkOrder(ctx, st, polish, core.WorkOrderCmdSubmitForReview))
	verifyID := r.taskID + "-verify-polish"
	if options.legacy {
		requireOK(t, st.CreateJob(ctx, core.Job{ID: verifyID, TaskID: r.taskID, Stage: core.StageVerify, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, r.verifyOrder(verifyID, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)))
	}
	active, err := For(st).CompleteAdvisoryPolishSubmission(ctx, r.taskID, job.ID, r.polishedHead, true)
	requireOK(t, err)
	if !active.PolishFastCloseActive || active.NextStage != core.StageVerify || active.PolishHeadSHA != r.polishedHead {
		t.Fatalf("polish submission left task %+v", active)
	}
	r.verify = r.claimVerify(first, verifyID, r.polishedHead, store.ReviewScopeDelta, r.approvedHead, !options.legacy)
	return r
}

func (r *polishRun) task() core.Task {
	r.t.Helper()
	task, err := r.x.Backend.GetTask(r.x.Context, r.taskID)
	requireOK(r.t, err)
	return task
}

func (r *polishRun) order(id string) core.WorkOrder {
	r.t.Helper()
	order, err := r.x.Backend.GetWorkOrder(r.x.Context, id)
	requireOK(r.t, err)
	return order
}

func (r *polishRun) events(kinds ...string) []core.Event {
	r.t.Helper()
	all, err := r.x.Backend.ListEvents(r.x.Context, r.taskID)
	requireOK(r.t, err)
	var out []core.Event
	for _, event := range all {
		if len(kinds) == 0 || slices.Contains(kinds, event.Kind) {
			out = append(out, event)
		}
	}
	return out
}

func (r *polishRun) recordSubmission(base, head, scope, baseline string) {
	r.t.Helper()
	requireOK(r.t, r.x.Backend.AppendEvent(r.x.Context, core.Event{TaskID: r.taskID, Kind: store.SubmissionComparisonEventKind, Payload: core.JSONPayload(map[string]any{
		"base_sha": base, "head_sha": head, "review_scope": scope, "review_baseline_sha": baseline})}))
}

// submit claims a new implement order and submits head from it.
func (r *polishRun) submit(id, head, baseline string) {
	r.t.Helper()
	st, ctx, now := r.x.Backend, r.x.Context, time.Now().UTC()
	_, err := CreateStageWorkOrder(ctx, st, core.Job{ID: id, TaskID: r.taskID, Stage: core.StageImplement, State: core.JobPending}, core.WorkOrder{ID: id, JobID: id, TaskID: r.taskID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now})
	requireOK(r.t, err)
	fix, err := ClaimWorkOrder(ctx, st, id, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("implementer"), SessionID: "fix-implementer", ClientToken: "fix-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(r.t, err)
	r.recordSubmission(strings.Repeat("0", 40), head, store.ReviewScopeDelta, baseline)
	fix.State, fix.HeadSHA = core.WorkOrderSubmitted, head
	requireOK(r.t, UpdateWorkOrder(ctx, st, fix, core.WorkOrderCmdSubmitForReview))
}

func (r *polishRun) verifyOrder(id, head, scope, baseline string) core.WorkOrder {
	now := time.Now().UTC()
	return core.WorkOrder{ID: id, JobID: id, TaskID: r.taskID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: head, ReviewScope: scope, BaselineSHA: baseline,
		QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
}

// claimVerify claims the verify order id at head, creating it first when asked,
// and opens its no-kit context.
func (r *polishRun) claimVerify(from verificationFixture, id, head, scope, baseline string, create bool) verificationFixture {
	r.t.Helper()
	t, st, ctx := r.t, r.x.Backend, r.x.Context
	if create {
		made, err := CreateStageWorkOrder(ctx, st, core.Job{ID: id, TaskID: r.taskID, Stage: core.StageVerify, State: core.JobPending}, r.verifyOrder(id, head, scope, baseline))
		requireOK(t, err)
		if !made {
			t.Fatalf("verify order %s was not created", id)
		}
	}
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "session-" + id, ClientToken: "token-" + id, Lease: time.Hour, ExecutionTimeout: time.Hour}
	claim.Requirements = []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the state", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}}}}}}
	order, err := ClaimWorkOrder(ctx, st, id, claim)
	requireOK(t, err)
	next := from
	next.access = store.VerificationAccess{TaskID: r.taskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ClientToken: claim.ClientToken, Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID}}
	next.revisions = []core.VerificationRevision{{Repository: from.revisions[0].Repository, RemoteIdentity: from.revisions[0].RemoteIdentity, SHA: head}}
	next.contextID, next.runID = "", ""
	next.contextID = next.apply(t, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: id, Context: &store.VerificationContext{ReviewScope: scope, BaselineSHA: baseline, Revisions: next.revisions, GoverningPins: next.pins,
		Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": next.revisions[0].Repository, "revision": head, "state": "no_manifest"})}}}).ID
	next.apply(t, store.VerificationCommand{Kind: store.VerificationRecordSelection, Selection: &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify",
		ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}})
	return next
}

func polishSeal(t *testing.T, v *verificationFixture, outcome, feedback string) store.VerificationCommand {
	t.Helper()
	submission := &store.VerificationSubmission{Outcome: outcome, Coverage: verificationFixtureCoverage(v.snapshot(t))}
	if outcome == "feedback" {
		submission.Feedback = feedback
		submission.Findings = []store.VerificationFinding{{Source: submission.Coverage.Sources[0].Source, Statement: polishFailureDetail}}
	}
	return store.VerificationCommand{Kind: store.VerificationSeal, Submission: submission}
}

// fail seals the failure of the polished commit and requires the task to stand
// at review.
func (r *polishRun) fail(feedback string) core.WorkOrder {
	r.t.Helper()
	r.verify.apply(r.t, polishSeal(r.t, &r.verify, "feedback", feedback))
	if task := r.task(); task.State != core.TaskQueued || task.NextStage != core.StageReview || task.ReviewedHeadSHA != r.polishedHead {
		r.t.Fatalf("failed polish verification left task %+v, want it queued for the review of %s", task, r.polishedHead)
	}
	return r.order(r.verify.access.WorkOrderID)
}

// running starts the task's stage when it waits in the queue.
func (r *polishRun) running() {
	r.t.Helper()
	if r.task().State == core.TaskQueued {
		_, err := taskops.New(r.x.Backend).Perform(r.x.Context, r.taskID, taskops.Command{Kind: core.TaskDispatchStart})
		requireOK(r.t, err)
	}
}

func (r *polishRun) toReview() core.Task {
	r.t.Helper()
	r.running()
	_, err := taskops.New(r.x.Backend).Perform(r.x.Context, r.taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
	requireOK(r.t, err)
	return r.task()
}

// failLate ends the polish pass before its verification fails. The marked verify
// order then completes with neither a success nor a failed context, and the task
// takes the ordinary route to implementation.
func (r *polishRun) failLate() {
	r.t.Helper()
	bounces := len(r.events("pipeline.bounced"))
	_, err := For(r.x.Backend).ClearAdvisoryPolishExemption(r.x.Context, r.taskID, r.order(r.verify.access.WorkOrderID).JobID, r.polishedHead, "head_superseded", "")
	requireOK(r.t, err)
	r.verify.apply(r.t, polishSeal(r.t, &r.verify, "feedback", polishFailureText))
	r.requireImplement()
	order := r.order(r.verify.access.WorkOrderID)
	if !order.PolishFailureReviewEnabled || order.State != core.WorkOrderCompleted || order.FailedPolishContextID != "" || order.VerificationContextID != "" || len(r.events("pipeline.bounced")) != bounces+1 {
		r.t.Fatalf("late failure order=%+v bounces=%d, want the mark, no context and one more bounce", order, len(r.events("pipeline.bounced")))
	}
}

// loseRecord brings the task to review while the newest verification of its
// polished commit is a marked failure without its record. The commit's earlier
// success is what lets the task get there.
func (r *polishRun) loseRecord() {
	r.t.Helper()
	r.failLate()
	if task := r.toReview(); task.NextStage != core.StageReview {
		r.t.Fatalf("task=%+v, want it at review", task)
	}
	orders, err := r.x.Backend.ListTaskWorkOrders(r.x.Context, r.taskID)
	requireOK(r.t, err)
	if _, failure := core.FailedPolishVerifyOrder(r.task(), orders); failure != core.PolishFailureUnrecorded || store.ReviewVerificationContextID(r.task(), orders) != r.approved {
		r.t.Fatalf("failure=%d cited=%s, want a missing record beside the earlier success %s", failure, store.ReviewVerificationContextID(r.task(), orders), r.approved)
	}
}

// loseRecordOfOpenRound fails the polished commit, opens its round, and then
// verifies the same commit again with a failure that has no record.
func (r *polishRun) loseRecordOfOpenRound(count int, prepare func([]core.WorkOrder)) []core.WorkOrder {
	r.t.Helper()
	r.fail(polishFailureText)
	seats := r.openRound(2, count)
	if prepare != nil {
		prepare(seats)
	}
	r.running()
	_, err := For(r.x.Backend).CompleteAdvisoryPolishSubmission(r.x.Context, r.taskID, r.taskID+"-implement-1", r.polishedHead, true)
	requireOK(r.t, err)
	r.running()
	r.verify = r.claimVerify(r.verify, r.taskID+"-verify-again", r.polishedHead, store.ReviewScopeDelta, r.approvedHead, true)
	r.loseRecord()
	return seats
}

// requireRefused requires act to give the refusal that contains want and to
// write nothing.
func (r *polishRun) requireRefused(label string, class error, want string, act func() error) {
	r.t.Helper()
	before := r.record()
	err := act()
	if err == nil || (class != nil && !errors.Is(err, class)) || !strings.Contains(err.Error(), want) {
		r.t.Fatalf("%s without the failure record: err=%v, want %q", label, err, want)
	}
	if after := r.record(); after != before {
		r.t.Fatalf("%s without the failure record wrote state:\nbefore=%s\nafter=%s", label, before, after)
	}
}

func (r *polishRun) setVerifyStage(on bool) error {
	_, err := taskops.ExecuteSetupChange(r.x.Context, r.x.Backend, r.taskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
		return r.x.Backend.ChangeTaskPolicyCommand(r.x.Context, lease, store.SetupChangeRequest{TaskID: r.taskID, RequestID: core.NewTaskID(), Reason: "change verification", Policy: &store.TaskPolicyChange{VerifyStage: &on}})
	})
	return err
}

func (r *polishRun) members(round, count int, head, scope, baseline string) ([]core.Job, []core.WorkOrder) {
	jobs, orders := seatMembers(r.taskID, round, count)
	for i := range orders {
		orders[i].HeadSHA, orders[i].ReviewScope, orders[i].BaselineSHA = head, scope, baseline
	}
	return jobs, orders
}

// openRound opens the round that judges the polished commit and returns its
// stored seats.
func (r *polishRun) openRound(round, count int) []core.WorkOrder {
	r.t.Helper()
	jobs, orders := r.members(round, count, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
	for i := range orders {
		// No caller supplies the failure that a seat judges.
		orders[i].VerificationContextID, orders[i].FailedPolishContextID, orders[i].FailedPolishFeedback = "forged-context", "forged-context", "forged text"
	}
	requireOK(r.t, CreateReviewRound(r.x.Context, r.x.Backend, r.taskID, jobs, orders))
	for i := range orders {
		orders[i] = r.order(orders[i].ID)
	}
	return orders
}

func (r *polishRun) requireBinding(label string, seat core.WorkOrder) {
	r.t.Helper()
	source := r.order(r.verify.access.WorkOrderID)
	if source.FailedPolishContextID == "" || seat.VerificationContextID != source.FailedPolishContextID || seat.FailedPolishContextID != source.FailedPolishContextID ||
		seat.FailedPolishFeedback != source.FailedPolishFeedback || seat.PolishFailureReviewEnabled {
		r.t.Fatalf("%s names context %q, failure %q with text %q, want the failure %q with text %q", label, seat.VerificationContextID, seat.FailedPolishContextID, seat.FailedPolishFeedback, source.FailedPolishContextID, source.FailedPolishFeedback)
	}
}

func (r *polishRun) claimSeat(id string) core.WorkOrder {
	r.t.Helper()
	seat, err := r.tryClaimSeat(id, "reviewer-"+id, time.Hour, time.Hour)
	requireOK(r.t, err)
	return seat
}

func (r *polishRun) tryClaimSeat(id, session string, lease, timeout time.Duration) (core.WorkOrder, error) {
	return ClaimWorkOrder(r.x.Context, r.x.Backend, id, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: session, ClientToken: session + "-token", Lease: lease, ExecutionTimeout: timeout})
}

func (r *polishRun) verdict(seat core.WorkOrder, verdict, contextID string) core.ReviewDecision {
	decision := core.ReviewDecision{TaskID: r.taskID, JobID: seat.JobID, ReviewWorkOrderID: seat.ID, ClaimSession: seat.SessionID, ReviewRound: seat.ReviewRound, ReviewSeat: seat.ReviewSeat,
		Verdict: verdict, ReasonCode: "assessed", Summary: "Seat assessed the commit", Feedback: fmt.Sprintf("Seat %d says %s.", seat.ReviewSeat, verdict), ReviewedCommitSHA: seat.HeadSHA, HeadSHA: seat.HeadSHA,
		ReviewScope: seat.ReviewScope, BaselineSHA: seat.BaselineSHA, CoveredPaths: []string{"internal/a.go"}, Reviewer: "user:reviewer", MaxBounces: 3, PolicyVersion: 1,
		VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{contextID}, RunIDs: []string{}, EvidenceIDs: []string{}, Mappings: []core.VerificationAssessmentMapping{
			{DocumentID: "req-fixture", Version: 1, AcceptanceCriterionID: "AC-1.1", EvidenceIDs: []string{}, Assessment: "The sealed result was read."}}}}
	if verdict == "changes_requested" {
		decision.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP2, Location: "internal/a.go:12", Problem: "the helper is wrong", RequestedFix: "return the new value"}}
	}
	return decision
}

func (r *polishRun) decide(decision core.ReviewDecision) error {
	ctx := store.WithActor(r.x.Context, store.Actor{ID: store.UserActorID("reviewer"), Role: core.ActorUser})
	return taskops.New(r.x.Backend).AcceptReviewDecision(ctx, decision)
}

// answer claims a seat and records its verdict on the failure it names.
func (r *polishRun) answer(id, verdict string) core.ReviewDecision {
	r.t.Helper()
	seat := r.claimSeat(id)
	decision := r.verdict(seat, verdict, seat.VerificationContextID)
	requireOK(r.t, r.decide(decision))
	return decision
}

// record is everything a refusal or a replay must leave alone.
func (r *polishRun) record() string {
	r.t.Helper()
	st, ctx := r.x.Backend, r.x.Context
	jobs, err := st.ListJobs(ctx, r.taskID)
	requireOK(r.t, err)
	orders, err := st.ListTaskWorkOrdersStored(ctx, r.taskID)
	requireOK(r.t, err)
	coverage, err := st.ListSeatApprovalCoverage(ctx, r.taskID)
	requireOK(r.t, err)
	interventions, err := st.ListInterventions(ctx, r.taskID)
	requireOK(r.t, err)
	findings, err := st.ListTaskFindings(ctx, r.taskID)
	requireOK(r.t, err)
	seats, err := st.ListReviewRoundSeats(ctx, r.taskID)
	requireOK(r.t, err)
	ratings, err := st.ListTaskRiskRatings(ctx, r.taskID)
	requireOK(r.t, err)
	return string(core.JSONPayload(map[string]any{"task": r.task(), "ratings": ratings, "jobs": jobs, "orders": orders, "coverage": coverage, "interventions": interventions, "findings": findings, "seats": seats, "events": r.events()}))
}

type polishSettlement struct {
	ReviewRound     int                        `json:"review_round"`
	Verdict         string                     `json:"verdict"`
	ReasonCode      string                     `json:"reason_code"`
	Summary         string                     `json:"summary"`
	Feedback        string                     `json:"feedback"`
	ApprovedHeadSHA string                     `json:"approved_head_sha"`
	Settlement      string                     `json:"settlement"`
	CancelledSeats  []int                      `json:"cancelled_seats"`
	CarriedSeats    []core.CarriedSeatApproval `json:"carried_seats"`
}

func (r *polishRun) settlements() []polishSettlement {
	r.t.Helper()
	var out []polishSettlement
	for _, event := range r.events("review.round_completed") {
		var settled polishSettlement
		requireOK(r.t, json.Unmarshal(event.Payload, &settled))
		out = append(out, settled)
	}
	return out
}

// requireRejected requires the one settlement and the one bounce that end the
// round of a failed polished commit, with the task back at implementation and
// no approved commit.
func (r *polishRun) requireRejected(reason, review string) polishSettlement {
	r.t.Helper()
	settled := r.settlements()
	if len(settled) != 2 {
		r.t.Fatalf("settlements=%+v, want the approving round and the failed one", settled)
	}
	last := settled[1]
	failure := r.order(r.verify.access.WorkOrderID).FailedPolishFeedback
	want := "Verification failed: " + failure
	if review != "" {
		want += "\nReview: " + review
	}
	if last.Verdict != "changes_requested" || last.ReasonCode != reason || last.ApprovedHeadSHA != "" || last.Feedback != want || !strings.Contains(last.Summary, "failed verification") {
		r.t.Fatalf("settlement=%+v, want reason %s and feedback %q", last, reason, want)
	}
	bounces := r.events("pipeline.bounced")
	if len(bounces) != 1 {
		r.t.Fatalf("one failure recorded %d bounces", len(bounces))
	}
	var bounce struct {
		Feedback   string `json:"feedback"`
		ReasonCode string `json:"reason_code"`
		Count      int    `json:"count"`
	}
	requireOK(r.t, json.Unmarshal(bounces[0].Payload, &bounce))
	if bounce.Feedback != want || bounce.ReasonCode != reason || bounce.Count != 1 {
		r.t.Fatalf("bounce=%+v, want reason %s and feedback %q", bounce, reason, want)
	}
	redirects := 0
	interventions, err := r.x.Backend.ListInterventions(r.x.Context, r.taskID)
	requireOK(r.t, err)
	for _, intervention := range interventions {
		if intervention.Action == core.InterventionRedirect {
			redirects++
			if intervention.Comment != want {
				r.t.Fatalf("redirect comment=%q, want %q", intervention.Comment, want)
			}
		}
	}
	if redirects != 1 {
		r.t.Fatalf("redirects=%d, want 1", redirects)
	}
	task := r.task()
	if task.ApprovedHeadSHA != "" || task.ApprovalStale || task.ReviewedHeadSHA != r.polishedHead || task.PolishFallbackDelta || task.PolishPending || task.PolishHeadSHA != "" || task.PolishBaselineSHA != "" {
		r.t.Fatalf("settled task=%+v, want no approved commit and no polish state", task)
	}
	return last
}

func (r *polishRun) requireImplement() {
	r.t.Helper()
	if task := r.task(); task.State != core.TaskQueued || task.NextStage != core.StageImplement || task.RecoveryStage != "" || task.GateKind != "" {
		r.t.Fatalf("task=%+v, want it queued for implementation", task)
	}
}

func runFailedPolish(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context

	t.Run("Open", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{seats: 2})
		queued := r.order(r.verify.access.WorkOrderID)
		if !queued.PolishFailureReviewEnabled || queued.FailedPolishContextID != "" {
			t.Fatalf("polish verify order=%+v, want its failure route set at creation", queued)
		}
		command := polishSeal(t, &r.verify, "feedback", polishFailureText)
		r.verify.apply(t, command)
		source := r.order(r.verify.access.WorkOrderID)
		if source.State != core.WorkOrderCompleted || source.VerificationContextID != "" || source.FailedPolishContextID != r.verify.contextID ||
			!strings.HasPrefix(source.FailedPolishFeedback, polishFailureText) || !strings.Contains(source.FailedPolishFeedback, polishFailureDetail) {
			t.Fatalf("failed verify order=%+v, want context %s kept apart from the success field with its text", source, r.verify.contextID)
		}
		task := r.task()
		if task.State != core.TaskQueued || task.NextStage != core.StageReview || task.RecoveryStage != "" || task.PolishFastCloseActive || !task.PolishFallbackDelta || task.PolishHeadSHA != r.polishedHead || task.PolishBaselineSHA != r.approvedHead {
			t.Fatalf("task=%+v, want it queued for the review of the polished commit", task)
		}
		if got := r.events("pipeline.bounced"); len(got) != 0 {
			t.Fatalf("the failure itself recorded %d bounces", len(got))
		}
		before := r.record()
		r.verify.apply(t, command)
		if after := r.record(); after != before {
			t.Fatalf("a replayed seal wrote state:\nbefore=%s\nafter=%s", before, after)
		}
		for _, seat := range r.openRound(2, 2) {
			r.requireBinding("opened seat", seat)
			if seat.HeadSHA != r.polishedHead || seat.ReviewScope != store.ReviewScopeDelta || seat.BaselineSHA != r.approvedHead {
				t.Fatalf("opened seat=%+v, want the comparison from the polish baseline", seat)
			}
		}
		for _, event := range r.events("work_order.created", "work_order.updated") {
			if strings.Contains(string(event.Payload), "failed_polish_feedback") {
				t.Fatalf("%s repeats the failure text: %s", event.Kind, event.Payload)
			}
		}
		named := 0
		for _, event := range r.events("work_order.created") {
			if strings.Contains(string(event.Payload), "failed_polish_context_id") {
				named++
			}
		}
		if named != 2 {
			t.Fatalf("%d created events name the failed context, want both seats", named)
		}
	})

	t.Run("Clear", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		seen := len(r.events())
		r.fail(polishFailureText)
		var kinds []string
		for _, event := range r.events()[seen:] {
			switch event.Kind {
			case "review.advisory_polish_exemption_cleared":
				var cleared struct {
					Reason   string `json:"reason"`
					Head     string `json:"head_sha"`
					Baseline string `json:"baseline_sha"`
				}
				requireOK(t, json.Unmarshal(event.Payload, &cleared))
				if cleared.Reason != "verification_failed" || cleared.Head != r.polishedHead || cleared.Baseline != r.approvedHead {
					t.Fatalf("cleared event=%+v", cleared)
				}
				kinds = append(kinds, event.Kind)
			case "task.state_changed", "pipeline.transition_decided":
				kinds = append(kinds, event.Kind)
			}
		}
		if want := []string{"review.advisory_polish_exemption_cleared", "task.state_changed", "pipeline.transition_decided"}; !slices.Equal(kinds, want) {
			t.Fatalf("events=%v, want %v", kinds, want)
		}
	})

	t.Run("Legacy", func(t *testing.T) {
		// An order without the creation mark keeps the route it was opened for.
		legacy := newPolishRun(t, x, polishRunOptions{legacy: true})
		if order := legacy.order(legacy.verify.access.WorkOrderID); order.PolishFailureReviewEnabled {
			t.Fatalf("legacy order=%+v carries the new route", order)
		}
		legacy.verify.apply(t, polishSeal(t, &legacy.verify, "feedback", polishFailureText))
		legacy.requireImplement()
		if order := legacy.order(legacy.verify.access.WorkOrderID); order.FailedPolishContextID != "" || order.FailedPolishFeedback != "" || len(legacy.events("pipeline.bounced")) != 1 {
			t.Fatalf("legacy failure order=%+v bounces=%d", order, len(legacy.events("pipeline.bounced")))
		}
		// The same seal on a marked order opens the round.
		marked := newPolishRun(t, x, polishRunOptions{})
		marked.fail(polishFailureText)
		// A failure of an ordinary commit bounces as before.
		ordinary := newVerificationFixtureTask(t, x, []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: strings.Repeat("a", 40)}}, func(task *core.Task) { task.SetupContract = polishPolicy(1) }, true)
		ordinary.apply(t, polishSeal(t, &ordinary, "feedback", polishFailureText))
		plain := &polishRun{x: x, t: t, taskID: ordinary.access.TaskID, verify: ordinary}
		plain.requireImplement()
		if order := plain.order(ordinary.access.WorkOrderID); order.PolishFailureReviewEnabled || order.FailedPolishContextID != "" || len(plain.events("pipeline.bounced")) != 1 {
			t.Fatalf("ordinary failure order=%+v bounces=%d", order, len(plain.events("pipeline.bounced")))
		}
		// A checkpoint of the polished commit is no failure and stays at verify.
		held := newPolishRun(t, x, polishRunOptions{})
		order, _ := sealVerificationCheckpoint(t, &held.verify, false)
		if task := held.task(); task.NextStage != core.StageVerify || !task.PolishFastCloseActive || order.FailedPolishContextID != "" || len(held.events("review.advisory_polish_exemption_cleared")) != 0 {
			t.Fatalf("checkpoint task=%+v order=%+v", task, order)
		}
	})

	t.Run("Changes", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{seats: 2})
		r.fail(polishFailureText)
		seats := r.openRound(2, 2)
		r.answer(seats[0].ID, "approve")
		if len(r.events("pipeline.bounced")) != 0 || len(r.settlements()) != 1 {
			t.Fatalf("one of two verdicts settled the round: %+v", r.settlements())
		}
		last := r.answer(seats[1].ID, "changes_requested")
		review := "Seat 1 (, ): Seat 1 says approve.\nSeat 2 (, ): Seat 2 says changes_requested."
		r.requireRejected("panel_changes_requested", review)
		r.requireImplement()
		before := r.record()
		requireOK(t, r.decide(last))
		if after := r.record(); after != before {
			t.Fatalf("a replayed verdict wrote state:\nbefore=%s\nafter=%s", before, after)
		}
	})

	t.Run("Unanimous", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*core.Task)
		}{
			{"gate_off", nil},
			{"merge_gate_on", func(task *core.Task) { task.MergeApproval = true }},
			{"risk_hold", func(task *core.Task) { task.SetupContract.Risk = polishHoldPolicy() }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newPolishRun(t, x, polishRunOptions{seats: 2, setup: tc.setup})
				r.fail(polishFailureText)
				seats := r.openRound(2, 2)
				r.answer(seats[0].ID, "approve")
				last := r.answer(seats[1].ID, "approve")
				r.requireRejected(store.FailedPolishReasonCode, "")
				r.requireImplement()
				coverage, err := st.ListSeatApprovalCoverage(ctx, r.taskID)
				requireOK(t, err)
				if len(coverage) != 0 {
					t.Fatalf("votes on a failed commit left coverage %+v", coverage)
				}
				if offers := r.events("review.advisory_polish_offered"); len(offers) != 1 {
					t.Fatalf("polish offers=%d, want only the first round's", len(offers))
				}
				before := r.record()
				requireOK(t, r.decide(last))
				if after := r.record(); after != before {
					t.Fatalf("a replayed verdict wrote state:\nbefore=%s\nafter=%s", before, after)
				}
			})
		}
	})

	t.Run("Cap", func(t *testing.T) {
		for _, verdict := range []string{"changes_requested", "approve"} {
			r := newPolishRun(t, x, polishRunOptions{})
			r.fail(polishFailureText)
			seat := r.claimSeat(r.openRound(2, 1)[0].ID)
			decision := r.verdict(seat, verdict, seat.VerificationContextID)
			decision.MaxBounces = 1
			requireOK(t, r.decide(decision))
			reason, review := "panel_changes_requested", "Seat 1 (, ): Seat 1 says changes_requested."
			if verdict == "approve" {
				reason, review = store.FailedPolishReasonCode, ""
			}
			r.requireRejected(reason, review)
			if task := r.task(); task.State != core.TaskAwaiting || task.NextStage != "" || task.RecoveryStage != core.StageImplement {
				t.Fatalf("task=%+v, want it waiting for a person at the bounce limit", task)
			}
			limits := r.events("pipeline.bounce_limit")
			if len(limits) != 1 {
				t.Fatalf("limit events=%d, want one", len(limits))
			}
			var limit struct {
				Count, Window int
				Feedback      string
			}
			requireOK(t, json.Unmarshal(limits[0].Payload, &limit))
			if limit.Count != 1 || limit.Window != 1 || !strings.Contains(limit.Feedback, polishFailureText) || strings.Contains(limit.Feedback, "says changes_requested") != (review != "") {
				t.Fatalf("limit=%+v for %s", limit, verdict)
			}
		}
		// A person's act restarts the window, and the count goes on.
		r := newPolishRun(t, x, polishRunOptions{})
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: r.taskID, Kind: "pipeline.bounced", ActorID: "review:earlier", ActorRole: core.ActorAgent, Payload: core.JSONPayload(map[string]any{"source": "mcp-review-panel"})}))
		requireOK(t, st.CreateIntervention(store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman}), core.Intervention{TaskID: r.taskID, ActorID: "operator", ActorRole: core.ActorHuman, Action: core.InterventionRedirect, ReasonCode: "continue", Comment: "Go on.", At: time.Now().UTC()}))
		r.fail(polishFailureText)
		seat := r.claimSeat(r.openRound(2, 1)[0].ID)
		decision := r.verdict(seat, "approve", seat.VerificationContextID)
		decision.MaxBounces = 2
		requireOK(t, r.decide(decision))
		bounces := r.events("pipeline.bounced")
		var counted struct {
			Count int `json:"count"`
		}
		requireOK(t, json.Unmarshal(bounces[len(bounces)-1].Payload, &counted))
		if counted.Count != 2 || len(r.events("pipeline.bounce_limit")) != 0 {
			t.Fatalf("count=%d limits=%d, want the second bounce below the restarted window", counted.Count, len(r.events("pipeline.bounce_limit")))
		}
		r.requireImplement()
	})

	t.Run("LimitText", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(strings.Repeat("é", 900))
		seat := r.claimSeat(r.openRound(2, 1)[0].ID)
		decision := r.verdict(seat, "changes_requested", seat.VerificationContextID)
		decision.MaxBounces, decision.Feedback = 1, strings.Repeat("ü", 900)
		requireOK(t, r.decide(decision))
		var limit struct {
			Feedback string `json:"feedback"`
		}
		requireOK(t, json.Unmarshal(r.events("pipeline.bounce_limit")[0].Payload, &limit))
		if got := len([]rune(limit.Feedback)); got != 512 || strings.Count(limit.Feedback, "é") < 200 || strings.Count(limit.Feedback, "ü") < 200 {
			t.Fatalf("limit text has %d runes, %d of the failure and %d of the review", got, strings.Count(limit.Feedback, "é"), strings.Count(limit.Feedback, "ü"))
		}
		if settled := r.settlements()[1]; strings.Count(settled.Feedback, "é") != 900 || strings.Count(settled.Feedback, "ü") != 900 {
			t.Fatalf("settlement cut a text: %d and %d", strings.Count(settled.Feedback, "é"), strings.Count(settled.Feedback, "ü"))
		}
	})

	t.Run("Risk", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{setup: func(task *core.Task) { task.SetupContract.Risk = polishHoldPolicy() }})
		r.fail(polishFailureText)
		created, err := taskops.ExecuteWorkOrder(ctx, st, r.taskID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (store.HeadRiskOrderResult, error) {
			return st.EnsureHeadRiskOrderCommand(ctx, lease, store.HeadRiskOrderRequest{TaskID: r.taskID, Subject: core.RiskOrderSubject{HeadSHA: r.polishedHead, BaseSHA: r.approvedHead}, ChangedPaths: []string{"internal/a.go"}, QueueTimeout: time.Hour})
		})
		requireOK(t, err)
		if !created.Created {
			t.Fatalf("risk order=%+v", created)
		}
		before := r.record()
		jobs, orders := r.members(2, 1, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
		if err = CreateReviewRound(ctx, st, r.taskID, jobs, orders); !errors.Is(err, store.ErrReviewRoundHeldByRiskOrder) {
			t.Fatalf("held round err=%v", err)
		}
		if after := r.record(); after != before {
			t.Fatalf("a held round wrote state:\nbefore=%s\nafter=%s", before, after)
		}
		_, err = taskops.ExecuteWorkOrder(ctx, st, r.taskID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			order, _, cancelErr := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: created.Order.ID, Reason: "storetest cancel"})
			return order, cancelErr
		})
		requireOK(t, err)
		r.requireBinding("seat after the hold", r.openRound(2, 1)[0])
	})

	t.Run("Retry", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(polishFailureText)
		seat := r.openRound(2, 1)[0]
		_, err := r.tryClaimSeat(seat.ID, "slow-reviewer", time.Hour, time.Nanosecond)
		requireOK(t, err)
		_, err = taskops.New(st).TickOrderClock(ctx, time.Now().UTC())
		requireOK(t, err)
		jobs, orders := r.members(3, 1, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
		forgeReviewContext(orders)
		result, err := RetryReviewRound(ctx, st, store.ReviewRoundRetryRequest{TaskID: r.taskID, RequestID: "retry-" + r.taskID, PriorRound: 2, Reason: "seat timed out", PRHead: r.polishedHead}, jobs, orders)
		requireOK(t, err)
		if len(result.WorkOrders) != 1 {
			t.Fatalf("retry result=%+v", result)
		}
		r.requireBinding("returned retry seat", result.WorkOrders[0])
		r.requireBinding("stored retry seat", r.order(orders[0].ID))
		r.answer(orders[0].ID, "approve")
		r.requireRejected(store.FailedPolishReasonCode, "")
		r.requireImplement()
	})

	t.Run("Recover", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{seats: 2})
		r.fail(polishFailureText)
		seats := r.openRound(2, 2)
		r.answer(seats[0].ID, "approve")
		_, err := ClaimWorkOrder(ctx, st, seats[1].ID, core.WorkOrderClaim{SessionID: "lost-reviewer", ClientToken: "lost-reviewer-token", Lease: time.Nanosecond, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		_, err = taskops.New(st).TickOrderClock(ctx, time.Now().UTC())
		requireOK(t, err)
		recovered, err := RecoverInterruptedReviewRound(ctx, st, store.InterruptedReviewRecoveryRequest{TaskID: r.taskID, RequestID: "recover-" + r.taskID, Round: 2}, time.Hour)
		requireOK(t, err)
		if len(recovered.RecoveredOrders) != 1 || len(recovered.RetainedOrders) != 1 {
			t.Fatalf("recovery=%+v, want the lost seat recovered and the answered one kept", recovered)
		}
		r.requireBinding("recovered seat", r.order(seats[1].ID))
		again := r.claimSeat(seats[1].ID)
		r.requireBinding("reclaimed seat", again)
		requireOK(t, r.decide(r.verdict(again, "approve", again.VerificationContextID)))
		r.requireRejected(store.FailedPolishReasonCode, "")
		r.requireImplement()
	})

	t.Run("Add", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(polishFailureText)
		r.openRound(2, 1)
		result, err := rs5Add(x, rs5Request(r.taskID, "polish-seat-"+r.taskID, 1))
		requireOK(t, err)
		if result.SeatCount != 2 {
			t.Fatalf("addition=%+v", result)
		}
		added := r.order(r.taskID + "-review-2-seat-2")
		r.requireBinding("added seat", added)
		r.answer(r.taskID+"-review-2-seat-1", "approve")
		r.answer(added.ID, "approve")
		r.requireRejected(store.FailedPolishReasonCode, "")
		r.requireImplement()
	})

	t.Run("Policy", func(t *testing.T) {
		change := func(r *polishRun, verify bool) store.SetupChangeResult {
			t.Helper()
			result, err := taskops.ExecuteSetupChange(ctx, st, r.taskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
				return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: r.taskID, RequestID: core.NewTaskID(), Reason: "change verification", Policy: &store.TaskPolicyChange{VerifyStage: &verify}})
			})
			requireOK(t, err)
			return result
		}
		// Turning verification off leaves the open round as it is, and its
		// approvals still do not bind.
		r := newPolishRun(t, x, polishRunOptions{seats: 2})
		r.fail(polishFailureText)
		seats := r.openRound(2, 2)
		change(r, false)
		if r.task().SetupContract.VerifyStage {
			t.Fatal("the verify stage stayed on")
		}
		for _, seat := range seats {
			kept := r.order(seat.ID)
			r.requireBinding("kept seat", kept)
			if kept.State != core.WorkOrderQueued {
				t.Fatalf("kept seat=%+v", kept)
			}
			r.answer(seat.ID, "approve")
		}
		r.requireRejected(store.FailedPolishReasonCode, "")
		r.requireImplement()

		// Turning it on again replaces the round with a new verify order. Off
		// once more, before any new result, the failure still stands.
		again := newPolishRun(t, x, polishRunOptions{})
		again.fail(polishFailureText)
		first := again.openRound(2, 1)[0]
		change(again, false)
		on := change(again, true)
		if again.task().NextStage != core.StageVerify || len(on.CreatedWorkOrders) != 1 || again.order(first.ID).State != core.WorkOrderCancelled {
			t.Fatalf("policy on=%+v task=%+v", on, again.task())
		}
		off := change(again, false)
		if again.task().NextStage != core.StageReview || len(off.CreatedWorkOrders) != 1 {
			t.Fatalf("policy off=%+v task=%+v", off, again.task())
		}
		seat := again.order(off.CreatedWorkOrders[0])
		again.requireBinding("handoff seat", seat)
		again.answer(seat.ID, "approve")
		again.requireRejected(store.FailedPolishReasonCode, "")
		again.requireImplement()
	})

	// The failure admits a review and never an approval, whatever the verify
	// stage setting is, and it never sends the task back to verification.
	t.Run("Guard", func(t *testing.T) {
		accept := func(taskID string) error {
			_, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskReviewAccept})
			return err
		}
		passed := sealedVerifyFixture(t, x)
		_, err := taskops.New(st).Perform(ctx, passed.access.TaskID, taskops.Command{Kind: core.TaskDispatchStart})
		requireOK(t, err)
		requireOK(t, accept(passed.access.TaskID))
		off := false
		for _, verify := range []bool{true, false} {
			r := newPolishRun(t, x, polishRunOptions{})
			r.fail(polishFailureText)
			seat := r.openRound(2, 1)[0]
			if !verify {
				_, err := taskops.ExecuteSetupChange(ctx, st, r.taskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
					return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: r.taskID, RequestID: core.NewTaskID(), Reason: "change verification", Policy: &store.TaskPolicyChange{VerifyStage: &off}})
				})
				requireOK(t, err)
			}
			r.claimSeat(seat.ID)
			before := r.record()
			if err := accept(r.taskID); err == nil || !strings.Contains(err.Error(), "verification is required before approval or merge") {
				t.Fatalf("verify stage %t: approval of the failed commit: %v", verify, err)
			}
			if after := r.record(); after != before {
				t.Fatalf("a refused approval wrote state:\nbefore=%s\nafter=%s", before, after)
			}
			_, err := taskops.New(st).Perform(ctx, r.taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
			requireOK(t, err)
			if task := r.task(); task.NextStage != core.StageReview {
				t.Fatalf("verify stage %t: the failed commit left review for %s", verify, task.NextStage)
			}
		}
	})

	// A failure whose record is missing is not the absence of a failure. The
	// commit's earlier success stands in for nothing: no seat opens, returns or
	// answers, and no approval binds.
	t.Run("Missing", func(t *testing.T) {
		const unready = "review requires completed verification for the submitted head"
		create := func(r *polishRun, round int) func() error {
			return func() error {
				jobs, orders := r.members(round, 1, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
				return CreateReviewRound(ctx, st, r.taskID, jobs, orders)
			}
		}
		accept := func(r *polishRun) func() error {
			return func() error {
				_, err := taskops.New(st).Perform(ctx, r.taskID, taskops.Command{Kind: core.TaskReviewAccept})
				return err
			}
		}

		// With its record, the failure comes before the earlier success.
		recorded := newPolishRun(t, x, polishRunOptions{sameHead: true})
		recorded.fail(polishFailureText)
		recorded.requireBinding("seat beside an earlier success", recorded.openRound(2, 1)[0])

		for _, verify := range []bool{true, false} {
			r := newPolishRun(t, x, polishRunOptions{sameHead: true})
			r.loseRecord()
			if !verify {
				requireOK(t, r.setVerifyStage(false))
			}
			r.running()
			r.requireRefused(fmt.Sprintf("a new round with verification %t", verify), nil, unready, create(r, 2))
			r.requireRefused(fmt.Sprintf("an approval with verification %t", verify), nil, "verification is required before approval or merge", accept(r))
		}

		// Seats that opened on the recorded failure meet the same answer.
		open := newPolishRun(t, x, polishRunOptions{sameHead: true, seats: 2, setup: func(task *core.Task) { task.SetupContract.Risk = polishHoldPolicy() }})
		var held core.WorkOrder
		seats := open.loseRecordOfOpenRound(2, func(seats []core.WorkOrder) { held = open.claimSeat(seats[0].ID) })
		open.requireRefused("a verdict", nil, unready, func() error { return open.decide(open.verdict(held, "approve", held.VerificationContextID)) })
		open.requireRefused("a verdict on the earlier success", nil, unready, func() error { return open.decide(open.verdict(held, "approve", open.approved)) })
		open.requireRefused("a claim", store.ErrReviewSeatVerifiedPins, unready, func() error {
			_, err := open.tryClaimSeat(seats[1].ID, "late-reviewer", time.Hour, time.Hour)
			return err
		})
		// The work order list reads its tasks in a batch and must give the same
		// answer as the claim.
		batched, err := st.ListTasksForRecovery(ctx, []string{open.taskID})
		requireOK(t, err)
		listed, err := st.ListWorkOrdersForTasks(ctx, []string{open.taskID})
		requireOK(t, err)
		if err = store.WorkOrderRecoveryRefusal(batched[open.taskID], open.order(seats[1].ID), listed); !errors.Is(err, store.ErrReviewSeatVerifiedPins) {
			t.Fatalf("the listed seat: err=%v, want the refusal of its claim", err)
		}
		open.requireRefused("an added seat", store.ErrReviewRoundNotOpen, unready, func() error {
			_, err := rs5Add(x, rs5Request(open.taskID, "missing-"+open.taskID, 1))
			return err
		})

		raised := newPolishRun(t, x, polishRunOptions{sameHead: true, setup: func(task *core.Task) {
			policy := polishHoldPolicy()
			policy.Tiers.High.AgentReviews = 2
			task.SetupContract.Risk = policy
		}})
		raised.loseRecordOfOpenRound(1, nil)
		raised.requireRefused("a seat of a raised tier", store.ErrReviewRoundNotOpen, unready, func() error {
			_, err := st.RaiseTaskRiskTier(rs5OperatorContext(x).Context, core.RiskRating{TaskID: raised.taskID, Tier: riskpolicy.TierHigh, Reason: "shared code", ActorID: "user:operator"}, store.RiskSeatSettings{WorkspaceReviewSeats: 1, QueueTimeout: time.Hour})
			return err
		})

		// A lost claim and an elapsed seat cannot come back either.
		lost := newPolishRun(t, x, polishRunOptions{sameHead: true})
		stopped := lost.loseRecordOfOpenRound(1, func(seats []core.WorkOrder) {
			_, err := ClaimWorkOrder(ctx, st, seats[0].ID, core.WorkOrderClaim{SessionID: "lost-reviewer", ClientToken: "lost-reviewer-token", Lease: time.Nanosecond, ExecutionTimeout: time.Hour})
			requireOK(t, err)
			_, err = taskops.New(st).TickOrderClock(ctx, time.Now().UTC())
			requireOK(t, err)
		})
		lost.requireRefused("a recovered round", store.ErrReviewRetryConflict, unready, func() error {
			_, err := RecoverInterruptedReviewRound(ctx, st, store.InterruptedReviewRecoveryRequest{TaskID: lost.taskID, RequestID: "recover-" + lost.taskID, Round: 2}, time.Hour)
			return err
		})
		lost.requireRefused("a recovered seat", store.ErrReviewSeatVerifiedPins, "", func() error {
			_, err := For(st).RecoverWorkOrder(rs5OperatorContext(x).Context, stopped[0].ID, "recover-seat-"+lost.taskID, time.Hour)
			return err
		})
		elapsed := newPolishRun(t, x, polishRunOptions{sameHead: true})
		elapsed.loseRecordOfOpenRound(1, func(seats []core.WorkOrder) {
			_, err := elapsed.tryClaimSeat(seats[0].ID, "slow-reviewer", time.Hour, time.Nanosecond)
			requireOK(t, err)
			_, err = taskops.New(st).TickOrderClock(ctx, time.Now().UTC())
			requireOK(t, err)
		})
		elapsed.requireRefused("a retried round", store.ErrReviewRetryConflict, unready, func() error {
			jobs, orders := elapsed.members(3, 1, elapsed.polishedHead, store.ReviewScopeDelta, elapsed.approvedHead)
			_, err := RetryReviewRound(ctx, st, store.ReviewRoundRetryRequest{TaskID: elapsed.taskID, RequestID: "retry-" + elapsed.taskID, PriorRound: 2, Reason: "seat timed out", PRHead: elapsed.polishedHead}, jobs, orders)
			return err
		})

		// Turning verification on starts a new verify order. Turning it off
		// before that one has a result would open seats on the missing record.
		handed := newPolishRun(t, x, polishRunOptions{sameHead: true})
		handed.loseRecordOfOpenRound(1, nil)
		requireOK(t, handed.setVerifyStage(false))
		requireOK(t, handed.setVerifyStage(true))
		if task := handed.task(); task.NextStage != core.StageVerify {
			t.Fatalf("task=%+v, want a new verification", task)
		}
		handed.requireRefused("a policy handoff", store.ErrSetupChangeConflict, unready, func() error { return handed.setVerifyStage(false) })
	})

	// What ends or never starts a missing record keeps its route.
	t.Run("MissingControls", func(t *testing.T) {
		approve := func(r *polishRun, round int, passed verificationFixture, head string) {
			t.Helper()
			passed.apply(t, polishSeal(t, &passed, "succeeded", ""))
			jobs, orders := r.members(round, 1, head, store.ReviewScopeDelta, r.approvedHead)
			requireOK(t, CreateReviewRound(ctx, st, r.taskID, jobs, orders))
			seat := r.claimSeat(orders[0].ID)
			if seat.VerificationContextID != passed.contextID || seat.FailedPolishContextID != "" {
				t.Fatalf("seat=%+v, want the later success %s", seat, passed.contextID)
			}
			requireOK(t, r.decide(r.verdict(seat, "approve", passed.contextID)))
			if task := r.task(); task.State != core.TaskApproved || task.ApprovedHeadSHA != head {
				t.Fatalf("task=%+v, want %s approved", task, head)
			}
		}
		// A later success of the same commit ends the failure. The move to
		// review lands on verify until there is one.
		later := newPolishRun(t, x, polishRunOptions{sameHead: true})
		later.loseRecord()
		if task := later.toReview(); task.NextStage != core.StageVerify {
			t.Fatalf("task=%+v, want it back at verification", task)
		}
		approve(later, 2, later.claimVerify(later.verify, later.taskID+"-verify-later", later.polishedHead, store.ReviewScopeDelta, later.approvedHead, true), later.polishedHead)

		// With verification off, such a task stays at review, dispatch refuses,
		// and its last attempt parks the task. A person turns verification on
		// and recovers the task, which verifies the commit again, also when no
		// seat of the commit ever opened. Only the new success is approved.
		for _, seats := range []int{0, 1} {
			parked := newPolishRun(t, x, polishRunOptions{sameHead: true})
			if seats == 0 {
				parked.loseRecord()
			} else {
				parked.loseRecordOfOpenRound(seats, nil)
			}
			requireOK(t, parked.setVerifyStage(false))
			perform := func(command taskops.Command) core.Task {
				t.Helper()
				command.ProjectStages = true
				_, err := taskops.New(st).Perform(ctx, parked.taskID, command)
				requireOK(t, err)
				return parked.task()
			}
			if task := parked.toReview(); task.NextStage != core.StageReview {
				t.Fatalf("%d seats: task=%+v, want it at review with verification off", seats, task)
			}
			perform(taskops.Command{Kind: core.TaskDispatchFailFinal, RecoveryStage: core.StageReview})
			requireOK(t, parked.setVerifyStage(true))
			task := parked.task()
			if task.State != core.TaskParked || core.TaskRedispatchStage(task) != core.StageReview {
				t.Fatalf("%d seats: task=%+v, want it parked for review", seats, task)
			}
			task = perform(taskops.Command{Kind: core.TaskRedispatchCommand(task.State), NextStage: core.TaskRedispatchStage(task)})
			if task.State != core.TaskQueued || task.NextStage != core.StageVerify || task.ApprovedHeadSHA != "" {
				t.Fatalf("%d seats: task=%+v, want a new verification and no approval", seats, task)
			}
			approve(parked, 2+seats, parked.claimVerify(parked.verify, parked.taskID+"-verify-parked", parked.polishedHead, store.ReviewScopeDelta, parked.approvedHead, true), parked.polishedHead)
		}

		// A marked order that passed after the polish exemption was disabled goes
		// to review on its own success.
		disabled := newPolishRun(t, x, polishRunOptions{})
		off := false
		_, err := taskops.ExecuteSetupChange(ctx, st, disabled.taskID, func(lease taskops.TaskLease) (store.SetupChangeResult, error) {
			return st.ChangeTaskPolicyCommand(ctx, lease, store.SetupChangeRequest{TaskID: disabled.taskID, RequestID: core.NewTaskID(), Reason: "disable the exemption", Policy: &store.TaskPolicyChange{AdvisoryPolishSkipReview: &off}})
		})
		requireOK(t, err)
		approve(disabled, 2, disabled.verify, disabled.polishedHead)

		// A marked order that failed after its polish pass ended bounces once,
		// and the next submission is verified and reviewed as usual.
		late := newPolishRun(t, x, polishRunOptions{})
		late.failLate()
		next := strings.Repeat("c", 40)
		late.submit(late.taskID+"-implement-2", next, late.approvedHead)
		if task := late.toReview(); task.NextStage != core.StageVerify {
			t.Fatalf("task=%+v, want the new commit verified", task)
		}
		approve(late, 2, late.claimVerify(late.verify, late.taskID+"-verify-next", next, store.ReviewScopeDelta, late.approvedHead, true), next)
		if got := len(late.events("pipeline.bounced")); got != 1 {
			t.Fatalf("bounces=%d, want one", got)
		}

		// An order without the mark leaves the earlier success to decide.
		legacy := newPolishRun(t, x, polishRunOptions{sameHead: true, legacy: true})
		legacy.verify.apply(t, polishSeal(t, &legacy.verify, "feedback", polishFailureText))
		legacy.requireImplement()
		if task := legacy.toReview(); task.NextStage != core.StageReview {
			t.Fatalf("task=%+v, want the old route", task)
		}
		jobs, orders := legacy.members(2, 1, legacy.polishedHead, store.ReviewScopeDelta, legacy.approvedHead)
		requireOK(t, CreateReviewRound(ctx, st, legacy.taskID, jobs, orders))
		if seat := legacy.order(orders[0].ID); seat.VerificationContextID != legacy.approved || seat.FailedPolishContextID != "" {
			t.Fatalf("seat=%+v, want the earlier success %s as before", seat, legacy.approved)
		}
	})

	t.Run("Pins", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		source := r.fail(polishFailureText)
		seat := r.openRound(2, 1)[0]
		// The claim sends newer authority, and the seat takes the failed
		// verification's versions.
		claimed, err := ClaimWorkOrder(ctx, st, seat.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "pin-reviewer", ClientToken: "pin-token", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: reviewPinRequirements(2, "Observe the changed state")})
		requireOK(t, err)
		r.requireBinding("claimed seat", claimed)
		if len(claimed.ServedRequirementSnapshot) != 1 || !reflect.DeepEqual(claimed.ServedRequirementSnapshot, source.ServedRequirementSnapshot) {
			t.Fatalf("claimed seat pins %s, want %s", core.JSONPayload(claimed.ServedRequirementSnapshot), core.JSONPayload(source.ServedRequirementSnapshot))
		}
	})

	t.Run("Read", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(polishFailureText)
		seat := r.claimSeat(r.openRound(2, 1)[0].ID)
		reads := map[string]core.WorkOrder{"claimed": seat, "single": r.order(seat.ID)}
		listed, err := st.ListWorkOrdersForTasks(ctx, []string{r.taskID})
		requireOK(t, err)
		stored, err := st.ListTaskWorkOrdersStored(ctx, r.taskID)
		requireOK(t, err)
		live, err := st.ListLiveWorkOrders(ctx)
		requireOK(t, err)
		for name, orders := range map[string][]core.WorkOrder{"task list": listed, "stored list": stored, "live list": live} {
			for _, order := range orders {
				if order.ID == seat.ID {
					reads[name] = order
				}
			}
		}
		if len(reads) != 5 {
			t.Fatalf("reads=%d, want the seat in every read", len(reads))
		}
		for name, order := range reads {
			r.requireBinding(name+" read", order)
			if !strings.Contains(order.FailedPolishFeedback, polishFailureText) || !strings.Contains(order.FailedPolishFeedback, polishFailureDetail) {
				t.Fatalf("%s read shows %q, want the failure and its finding", name, order.FailedPolishFeedback)
			}
		}
		single, err := st.(store.VerificationReviewReader).ReadVerificationReview(ctx, r.taskID, seat.ID)
		requireOK(t, err)
		batch, err := st.(store.VerificationReviewBatchReader).ReadVerificationReviews(ctx, []store.VerificationReviewRef{{TaskID: r.taskID, OrderID: seat.ID}})
		requireOK(t, err)
		for name, state := range map[string]store.VerificationReviewState{"single": single, "batch": batch[seat.ID]} {
			failed, failure := core.FailedPolishVerifyOrder(r.task(), state.VerifyOrders)
			if failure != core.PolishFailureRecorded || failed.ID != r.verify.access.WorkOrderID || failed.FailedPolishContextID != r.verify.contextID {
				t.Fatalf("%s verification read names %+v, want the failed verify order", name, failed)
			}
		}
	})

	t.Run("Reject", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(polishFailureText)
		seat := r.claimSeat(r.openRound(2, 1)[0].ID)
		foreign := newPolishRun(t, x, polishRunOptions{})
		foreign.fail(polishFailureText)
		refused := func(run *polishRun, label string, decision core.ReviewDecision) {
			t.Helper()
			before := run.record()
			if err := run.decide(decision); !errors.Is(err, store.ErrVerificationState) {
				t.Fatalf("%s: err=%v, want the refusal of a context that is not current", label, err)
			}
			if after := run.record(); after != before {
				t.Fatalf("%s wrote state:\nbefore=%s\nafter=%s", label, before, after)
			}
		}
		refused(r, "the success of the earlier commit", r.verdict(seat, "approve", r.approved))
		refused(r, "another task's failed polish", r.verdict(seat, "changes_requested", foreign.verify.contextID))
		refused(r, "an unknown context", r.verdict(seat, "changes_requested", "unknown-context"))
		// The stored records admit the citation. Each change of one record
		// leaves an otherwise matching citation without its polish failure.
		state, err := st.(store.VerificationReviewReader).ReadVerificationReview(ctx, r.taskID, seat.ID)
		requireOK(t, err)
		cite := func(edit func(task *core.Task, seat, source *core.WorkOrder)) error {
			changed, task := state, r.task()
			changed.VerifyOrders = slices.Clone(state.VerifyOrders)
			if edit != nil {
				for i := range changed.VerifyOrders {
					edit(&task, &changed.Order, &changed.VerifyOrders[i])
				}
			}
			decision := r.verdict(seat, "changes_requested", r.verify.contextID)
			return store.ValidateSealedVerificationReview(task, &decision, changed)
		}
		requireOK(t, cite(nil))
		for label, edit := range map[string]func(task *core.Task, seat, source *core.WorkOrder){
			"a failure that was no polish pass": func(_ *core.Task, _, source *core.WorkOrder) { source.PolishFailureReviewEnabled = false },
			"another failed context":            func(_ *core.Task, _, source *core.WorkOrder) { source.FailedPolishContextID = "other" },
			"a failure without its record":      func(_ *core.Task, _, source *core.WorkOrder) { source.FailedPolishContextID = "" },
			"another failure text":              func(_ *core.Task, _, source *core.WorkOrder) { source.FailedPolishFeedback = "other" },
			"another verified commit":           func(_ *core.Task, _, source *core.WorkOrder) { source.HeadSHA = r.approvedHead },
			"a seat that names no failure":      func(_ *core.Task, seat, _ *core.WorkOrder) { seat.FailedPolishContextID = "" },
			"a task with no failed polish pass": func(task *core.Task, _, _ *core.WorkOrder) { task.PolishFallbackDelta = false },
		} {
			if err := cite(edit); !errors.Is(err, store.ErrVerificationState) {
				t.Fatalf("%s: err=%v, want the refusal of a context that is not current", label, err)
			}
		}
		requireOK(t, r.decide(r.verdict(seat, "approve", r.verify.contextID)))
		r.requireRejected(store.FailedPolishReasonCode, "")

		// A failure of an ordinary commit opens no round and backs no verdict.
		ordinary := newVerificationFixtureTask(t, x, []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: strings.Repeat("a", 40)}}, func(task *core.Task) { task.SetupContract = polishPolicy(1) }, true)
		ordinary.apply(t, polishSeal(t, &ordinary, "feedback", polishFailureText))
		plain := &polishRun{x: x, t: t, taskID: ordinary.access.TaskID, verify: ordinary}
		open := func(round int, head string) error {
			jobs, orders := plain.members(round, 1, head, "", "")
			return CreateReviewRound(ctx, st, plain.taskID, jobs, orders)
		}
		before := plain.record()
		if err := open(1, ordinary.revisions[0].SHA); err == nil || !strings.Contains(err.Error(), "review requires completed verification") {
			t.Fatalf("an ordinary failure opened a round: %v", err)
		}
		if after := plain.record(); after != before {
			t.Fatalf("a refused round wrote state:\nbefore=%s\nafter=%s", before, after)
		}
		later := verifyOrderAfterResubmission(t, x, ordinary, strings.Repeat("c", 40))
		later.apply(t, polishSeal(t, &later, "succeeded", ""))
		requireOK(t, open(1, strings.Repeat("c", 40)))
		plainSeat := plain.claimSeat(plain.taskID + "-review-1-seat-1")
		if plainSeat.FailedPolishContextID != "" || plainSeat.VerificationContextID != later.contextID {
			t.Fatalf("ordinary seat=%+v, want the later success", plainSeat)
		}
		refused(plain, "an ordinary failure", plain.verdict(plainSeat, "changes_requested", ordinary.contextID))
		requireOK(t, plain.decide(plain.verdict(plainSeat, "approve", later.contextID)))
		if task := plain.task(); task.State != core.TaskApproved || task.ApprovedHeadSHA != strings.Repeat("c", 40) {
			t.Fatalf("the verified commit was not approved: %+v", task)
		}
	})

	t.Run("Fast", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{seats: 2, setup: func(task *core.Task) { task.SetupContract.Review.FailFast = true }})
		r.fail(polishFailureText)
		seats := r.openRound(2, 2)
		r.answer(seats[0].ID, "changes_requested")
		settled := r.requireRejected("panel_changes_requested", "Seat 1 (, ): Seat 1 says changes_requested.")
		if settled.Settlement != store.ReviewFailFastSettlement || !slices.Equal(settled.CancelledSeats, []int{2}) || r.order(seats[1].ID).State != core.WorkOrderCancelled {
			t.Fatalf("settlement=%+v sibling=%s, want the unfinished seat retired", settled, r.order(seats[1].ID).State)
		}
		r.requireImplement()
	})

	t.Run("Kept", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{seats: 2})
		r.fail(polishFailureText)
		coverage, err := st.ListSeatApprovalCoverage(ctx, r.taskID)
		requireOK(t, err)
		if len(coverage) != 2 {
			t.Fatalf("round 1 coverage=%+v, want both seats", coverage)
		}
		jobs, orders := r.members(2, 2, r.polishedHead, store.ReviewScopeDelta, r.approvedHead)
		seats := store.ReviewRoundSeatResolution{SeatCount: 2, Source: store.ReviewSeatSourceMinimum, MinimumSeatCount: 2, FloorSeatCount: 2, CarriedSeats: []core.CarriedSeatApproval{{SeatIndex: 1, ApprovedHeadSHA: r.approvedHead, CarriedFromRound: 1, ReviewWorkOrderID: r.taskID + "-review-1-seat-1"}}}
		_, err = taskops.ExecuteWorkOrder(ctx, st, r.taskID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
			return struct{}{}, st.CreateReviewRoundCommand(ctx, lease, r.taskID, seats, jobs[1:], orders[1:])
		})
		requireOK(t, err)
		r.answer(orders[1].ID, "approve")
		if settled := r.requireRejected(store.FailedPolishReasonCode, ""); len(settled.CarriedSeats) != 1 || settled.CarriedSeats[0].SeatIndex != 1 {
			t.Fatalf("settlement=%+v, want the kept approval named", settled)
		}
		coverage, err = st.ListSeatApprovalCoverage(ctx, r.taskID)
		requireOK(t, err)
		if len(coverage) != 1 || coverage[0].SeatIndex != 1 || coverage[0].ApprovedHeadSHA != r.approvedHead {
			t.Fatalf("coverage=%+v, want only the kept approval of the earlier commit", coverage)
		}
	})

	t.Run("Successor", func(t *testing.T) {
		r := newPolishRun(t, x, polishRunOptions{})
		r.fail(polishFailureText)
		failed := r.verify
		r.answer(r.openRound(2, 1)[0].ID, "approve")
		r.requireRejected(store.FailedPolishReasonCode, "")
		orders, err := st.ListTaskWorkOrders(ctx, r.taskID)
		requireOK(t, err)
		if head, ok := store.JudgedHead(r.events(), orders); !ok || head != r.polishedHead {
			t.Fatalf("judged head=%q ok=%t, want the failed commit that the seats answered on", head, ok)
		}
		if rejected, ok := store.RejectedSubmissionHead(r.events()); !ok || rejected.HeadSHA != r.polishedHead || rejected.ReasonCode != store.FailedPolishReasonCode {
			t.Fatalf("rejected submission=%+v ok=%t", rejected, ok)
		}
		// A new commit goes through verification, and its approval binds.
		next := strings.Repeat("c", 40)
		r.submit(r.taskID+"-implement-2", next, r.polishedHead)
		_, err = taskops.New(st).Perform(ctx, r.taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
		requireOK(t, err)
		if task := r.task(); task.NextStage != core.StageVerify {
			t.Fatalf("the new commit skipped verification: %+v", task)
		}
		passed := r.claimVerify(failed, r.taskID+"-verify-fix", next, store.ReviewScopeDelta, r.polishedHead, true)
		if order := r.order(passed.access.WorkOrderID); order.PolishFailureReviewEnabled {
			t.Fatalf("an ordinary verify order carries the polish route: %+v", order)
		}
		passed.apply(t, polishSeal(t, &passed, "succeeded", ""))
		jobs, members := r.members(3, 1, next, store.ReviewScopeDelta, r.polishedHead)
		requireOK(t, CreateReviewRound(ctx, st, r.taskID, jobs, members))
		seat := r.claimSeat(members[0].ID)
		if seat.FailedPolishContextID != "" || seat.FailedPolishFeedback != "" || seat.VerificationContextID != passed.contextID {
			t.Fatalf("seat=%+v, want the later success and no failure", seat)
		}
		before := r.record()
		if err = r.decide(r.verdict(seat, "approve", failed.contextID)); !errors.Is(err, store.ErrVerificationState) {
			t.Fatalf("the failure of the earlier commit backed a verdict: %v", err)
		}
		if after := r.record(); after != before {
			t.Fatalf("a refused verdict wrote state:\nbefore=%s\nafter=%s", before, after)
		}
		requireOK(t, r.decide(r.verdict(seat, "approve", passed.contextID)))
		if task := r.task(); task.State != core.TaskApproved || task.ApprovedHeadSHA != next || len(r.events("pipeline.bounced")) != 1 {
			t.Fatalf("task=%+v bounces=%d, want the verified commit approved after one bounce", task, len(r.events("pipeline.bounced")))
		}
	})

	t.Run("Pass", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*core.Task)
			binds bool
		}{
			{"gate_off", nil, true},
			{"merge_gate_on", func(task *core.Task) { task.MergeApproval = true }, false},
			{"risk_hold", func(task *core.Task) { task.SetupContract.Risk = polishHoldPolicy() }, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := newPolishRun(t, x, polishRunOptions{setup: tc.setup})
				r.verify.apply(t, polishSeal(t, &r.verify, "succeeded", ""))
				task := r.task()
				if tc.binds && (task.State != core.TaskApproved || task.ApprovedHeadSHA != r.polishedHead) {
					t.Fatalf("task=%+v, want the polished commit approved", task)
				}
				if !tc.binds && (task.State != core.TaskAwaiting || task.GateKind != core.GateKindMergeApproval || task.ApprovedHeadSHA != "") {
					t.Fatalf("task=%+v, want it at the merge gate with no approved commit", task)
				}
				if task.ReviewedHeadSHA != r.polishedHead || task.PolishFastCloseActive || task.PolishFallbackDelta || task.PolishHeadSHA != "" {
					t.Fatalf("task=%+v, want the polished commit reviewed and no polish state", task)
				}
				if rounds := r.events("review.round_created"); len(rounds) != 1 || len(r.events("review.advisory_polish_fast_closed")) != 1 || len(r.events("pipeline.bounced")) != 0 {
					t.Fatalf("rounds=%d fast closes=%d bounces=%d, want only the first round and one fast close", len(rounds), len(r.events("review.advisory_polish_fast_closed")), len(r.events("pipeline.bounced")))
				}
				order := r.order(r.verify.access.WorkOrderID)
				if order.VerificationContextID != r.verify.contextID || order.FailedPolishContextID != "" {
					t.Fatalf("verify order=%+v, want the success recorded", order)
				}
			})
		}
	})
}

// polishHoldPolicy enforces one recorded approval at every tier, so an accepted
// change waits for a person.
func polishHoldPolicy() *riskpolicy.Policy {
	one := riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1}
	return &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.Table{Low: one, Medium: one, High: one}}
}

// PolishTask drives one task to the claimed verify order of its polished commit
// for tests outside this package. Every step goes through real claims, seals
// and verdicts.
type PolishTask struct {
	TaskID       string
	ApprovedHead string
	PolishedHead string
	run          *polishRun
}

// NewPolishTask returns a one-seat task whose polished commit waits for its
// verification result. setup adjusts the task before it is created.
func NewPolishTask(t *testing.T, x Fixture, setup func(*core.Task)) *PolishTask {
	t.Helper()
	return polishTask(newPolishRun(t, x, polishRunOptions{setup: setup}))
}

// NewReverifiedPolishTask is NewPolishTask for a commit that passed an earlier
// verification.
func NewReverifiedPolishTask(t *testing.T, x Fixture, setup func(*core.Task)) *PolishTask {
	t.Helper()
	return polishTask(newPolishRun(t, x, polishRunOptions{setup: setup, sameHead: true}))
}

func polishTask(run *polishRun) *PolishTask {
	return &PolishTask{TaskID: run.taskID, ApprovedHead: run.approvedHead, PolishedHead: run.polishedHead, run: run}
}

// LoseRecord leaves the task at review with a failed verification that has no
// record. Only a task of NewReverifiedPolishTask can get there.
func (p *PolishTask) LoseRecord() {
	p.run.t.Helper()
	p.run.loseRecord()
}

// Fail seals the failed verification of the polished commit and returns its
// verify order.
func (p *PolishTask) Fail() core.WorkOrder {
	p.run.t.Helper()
	return p.run.fail(polishFailureText)
}

// Answer claims a review seat of the task and records its verdict.
func (p *PolishTask) Answer(id, verdict string) {
	p.run.t.Helper()
	p.run.answer(id, verdict)
}
