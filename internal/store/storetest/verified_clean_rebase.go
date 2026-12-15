package storetest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runVerifiedCleanRebase proves on every backend that a succeeded verification
// rebinds a stale approval with no review round only for the exact head whose
// clean rebase the refresh recorded, that the rebind is one write set, and
// that a failed verification or a replacement head ends the exemption
// (req-review-gates-evidence AC-4.4; component-verification-service).
func runVerifiedCleanRebase(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	rebased, replacement := strings.Repeat("c", 40), strings.Repeat("e", 40)
	// refreshFor marks the fixture's approval stale at scope for reason, as
	// dispatch does. refresh names the reason that fits the scope.
	refreshFor := func(t *testing.T, scope, reason string) verificationFixture {
		t.Helper()
		v := sealedVerifyFixtureTask(t, x, func(task *core.Task) { task.SetupContract.MaxBounces = 3 })
		requireOK(t, st.BindTaskApproval(ctx, v.access.TaskID, v.revisions[0].SHA))
		changed, err := st.MarkTaskApprovalStale(ctx, v.access.TaskID, v.revisions[0].SHA, rebased, scope, reason)
		requireOK(t, err)
		if !changed {
			t.Fatal("the new head did not stale the approval")
		}
		return v
	}
	refresh := func(t *testing.T, scope string) verificationFixture {
		t.Helper()
		if scope == config.RefreshReviewNone {
			return refreshFor(t, scope, store.RefreshReasonCleanRebase)
		}
		return refreshFor(t, scope, "head-changed")
	}
	toVerify := func(t *testing.T, taskID string) {
		t.Helper()
		task, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		if task.State == core.TaskQueued {
			_, err = taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskDispatchStart})
			requireOK(t, err)
		}
		_, err = taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskStageAdvance, NextStage: core.StageReview, ProjectStages: true})
		requireOK(t, err)
	}
	seal := func(t *testing.T, v *verificationFixture, outcome string) store.VerificationCommand {
		t.Helper()
		submission := &store.VerificationSubmission{Outcome: outcome, Coverage: verificationFixtureCoverage(v.snapshot(t))}
		if outcome == "feedback" {
			submission.Feedback = "The rebased head fails its check."
			submission.Findings = []store.VerificationFinding{{Source: submission.Coverage.Sources[0].Source, Statement: "The rebased head fails its check."}}
		}
		return store.VerificationCommand{Kind: store.VerificationSeal, Submission: submission}
	}
	current := func(t *testing.T, taskID string) core.Task {
		t.Helper()
		task, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		return task
	}
	skips := func(t *testing.T, taskID string) []map[string]string {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		var out []map[string]string
		for _, event := range events {
			if event.Kind == "review.refresh_skipped" {
				payload := map[string]string{}
				requireOK(t, json.Unmarshal(event.Payload, &payload))
				out = append(out, payload)
			}
		}
		return out
	}
	// reviewed requires that the verified head waits for review with its
	// approval still stale.
	reviewed := func(t *testing.T, taskID, head string) {
		t.Helper()
		task := current(t, taskID)
		if task.State == core.TaskApproved || task.NextStage != core.StageReview || !task.ApprovalStale || task.RefreshHeadSHA != head || task.ApprovedHeadSHA == head {
			t.Fatalf("verified head skipped its review: %+v", task)
		}
		if got := skips(t, taskID); len(got) != 0 {
			t.Fatalf("a reviewed head recorded a skip: %v", got)
		}
	}

	t.Run("RecordedHeadRebinds", func(t *testing.T) {
		v := refresh(t, config.RefreshReviewNone)
		toVerify(t, v.access.TaskID)
		approved := v.revisions[0].SHA
		next := verifyOrderAtHead(t, x, v, rebased)
		next.apply(t, seal(t, &next, "succeeded"))
		task := current(t, v.access.TaskID)
		if task.State != core.TaskApproved || task.NextStage != "" || task.RecoveryStage != "" || task.GateKind != "" || task.ApprovalStale ||
			task.ReviewedHeadSHA != rebased || task.ApprovedHeadSHA != rebased || task.RefreshBaselineSHA != "" || task.RefreshHeadSHA != "" || task.RefreshReviewScope != "" {
			t.Fatalf("verified clean rebase left task %+v", task)
		}
		order, err := st.GetWorkOrder(ctx, next.access.WorkOrderID)
		requireOK(t, err)
		if order.State != core.WorkOrderCompleted || order.VerificationContextID != next.contextID {
			t.Fatalf("verify order=%+v, want completed with its context", order)
		}
		got := skips(t, task.ID)
		if len(got) != 1 || got[0]["reason_code"] != store.RefreshReasonCleanRebase || got[0]["approved_head"] != approved || got[0]["new_head"] != rebased {
			t.Fatalf("skip evidence=%v", got)
		}
		orders, err := st.ListTaskWorkOrders(ctx, task.ID)
		requireOK(t, err)
		for _, order := range orders {
			if order.Stage == core.StageReview {
				t.Fatalf("the skipped review opened order %s", order.ID)
			}
		}
	})

	t.Run("FailedWriteKeepsTheStaleApproval", func(t *testing.T) {
		v := refresh(t, config.RefreshReviewNone)
		toVerify(t, v.access.TaskID)
		next := verifyOrderAtHead(t, x, v, rebased)
		before := current(t, v.access.TaskID)
		type rest struct {
			order  core.WorkOrderState
			job    core.JobState
			events int
			sealed bool
		}
		observe := func() rest {
			t.Helper()
			order, err := st.GetWorkOrder(ctx, next.access.WorkOrderID)
			requireOK(t, err)
			jobs, err := st.ListJobs(ctx, v.access.TaskID)
			requireOK(t, err)
			events, err := st.ListEvents(ctx, v.access.TaskID)
			requireOK(t, err)
			out := rest{order: order.State, events: len(events), sealed: next.snapshot(t).Contexts[0].SealedAt != nil}
			for _, job := range jobs {
				if job.ID == order.JobID {
					out.job = job.State
				}
			}
			return out
		}
		unsealed := observe()
		reached := false
		fault := errors.New("injected queue fault")
		_, err := st.ApplyVerification(store.WithVerificationFault(next.ctx, func(step string) error {
			if step == "queue" {
				reached = true
				return fault
			}
			return nil
		}), next.command(seal(t, &next, "succeeded")))
		if err == nil || !reached {
			t.Fatalf("err=%v reached=%t, want the injected queue fault", err, reached)
		}
		after := current(t, v.access.TaskID)
		if after.State != before.State || !after.ApprovalStale || after.ApprovedHeadSHA != before.ApprovedHeadSHA || after.RefreshReviewScope != config.RefreshReviewNone || len(skips(t, after.ID)) != 0 {
			t.Fatalf("a failed seal left part of the rebind: %+v", after)
		}
		if got := observe(); got != unsealed {
			t.Fatalf("a failed seal left order, job, events, or context at %+v, want %+v", got, unsealed)
		}
		// The same seal succeeds once the fault is gone.
		next.apply(t, seal(t, &next, "succeeded"))
		if after = current(t, v.access.TaskID); after.State != core.TaskApproved || after.ApprovedHeadSHA != rebased || len(skips(t, after.ID)) != 1 {
			t.Fatalf("the retried seal left task %+v", after)
		}
	})

	for _, scope := range []string{config.RefreshReviewDelta, config.RefreshReviewFull} {
		t.Run("ReviewedScope/"+scope, func(t *testing.T) {
			v := refresh(t, scope)
			toVerify(t, v.access.TaskID)
			next := verifyOrderAtHead(t, x, v, rebased)
			next.apply(t, seal(t, &next, "succeeded"))
			reviewed(t, v.access.TaskID, rebased)
		})
	}

	// A none scope without the recorded proof comes from a legacy frozen
	// policy. It keeps the review it always had.
	t.Run("LegacyNoneIsReviewed", func(t *testing.T) {
		v := refreshFor(t, config.RefreshReviewNone, "head-changed")
		toVerify(t, v.access.TaskID)
		next := verifyOrderAtHead(t, x, v, rebased)
		next.apply(t, seal(t, &next, "succeeded"))
		reviewed(t, v.access.TaskID, rebased)
		// The round that dispatch builds from the task must be able to submit
		// with the sealed context, so its scope is the verify order's.
		task := current(t, v.access.TaskID)
		verify, err := st.GetWorkOrder(ctx, next.access.WorkOrderID)
		requireOK(t, err)
		if task.RefreshReviewScope != verify.ReviewScope {
			t.Fatalf("unproven refresh reviews at %q, but its context is sealed at %q", task.RefreshReviewScope, verify.ReviewScope)
		}
		jobs, orders := reviewRound(task.ID, 1)
		jobs, orders = jobs[:1], orders[:1]
		orders[0].ReviewKind, orders[0].HeadSHA, orders[0].BaselineSHA, orders[0].ReviewScope = "refresh", task.RefreshHeadSHA, task.RefreshBaselineSHA, task.RefreshReviewScope
		requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, orders))
		seat, err := ClaimWorkOrder(ctx, st, orders[0].ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("reviewer"), SessionID: "legacy-review", ClientToken: "legacy-review-token", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: verify.ServedRequirementSnapshot})
		requireOK(t, err)
		reviewer := store.WithActor(ctx, store.Actor{ID: store.UserActorID("reviewer"), Role: core.ActorUser})
		requireOK(t, taskops.New(st).AcceptReviewDecision(reviewer, core.ReviewDecision{TaskID: task.ID, JobID: seat.JobID, ReviewWorkOrderID: seat.ID, ClaimSession: "legacy-review", ReviewRound: 1, ReviewSeat: 1,
			Verdict: "approve", ReasonCode: "approved", Summary: "The refreshed head is reviewed", ReviewedCommitSHA: rebased, HeadSHA: rebased, BaselineSHA: seat.BaselineSHA, ReviewKind: "refresh", ReviewScope: seat.ReviewScope, Reviewer: "user:reviewer", MaxBounces: 3,
			VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{next.contextID}, RunIDs: []string{}, EvidenceIDs: []string{},
				Mappings: []core.VerificationAssessmentMapping{{DocumentID: "req-fixture", Version: 1, AcceptanceCriterionID: "AC-1.1", EvidenceIDs: []string{}, Assessment: "The fixture has no executable requirement"}}}}))
		if task = current(t, task.ID); task.State != core.TaskApproved || task.ApprovedHeadSHA != rebased || task.ApprovalStale {
			t.Fatalf("the reviewed legacy refresh left task %+v", task)
		}
	})

	// A failed verification ends the exemption for a fix and for the same
	// head alike.
	for name, head := range map[string]string{"NewHead": replacement, "SameHead": rebased} {
		t.Run("FeedbackEndsTheExemption/"+name, func(t *testing.T) {
			v := refresh(t, config.RefreshReviewNone)
			toVerify(t, v.access.TaskID)
			next := verifyOrderAtHead(t, x, v, rebased)
			next.apply(t, seal(t, &next, "feedback"))
			task := current(t, v.access.TaskID)
			if task.NextStage != core.StageImplement || !task.ApprovalStale || task.RefreshReviewScope != config.RefreshReviewFull || task.RefreshHeadSHA != rebased {
				t.Fatalf("failed verification left task %+v", task)
			}
			requireOK(t, st.AdvanceTaskRefreshHead(ctx, task.ID, head))
			fixed := verifyOrderAfterResubmission(t, x, next, head)
			fixed.apply(t, seal(t, &fixed, "succeeded"))
			reviewed(t, task.ID, head)
		})
	}

	t.Run("ReplacementHeadIsReviewed", func(t *testing.T) {
		v := refresh(t, config.RefreshReviewNone)
		requireOK(t, st.AdvanceTaskRefreshHead(ctx, v.access.TaskID, replacement))
		toVerify(t, v.access.TaskID)
		next := verifyOrderAtHead(t, x, v, replacement)
		next.apply(t, seal(t, &next, "succeeded"))
		reviewed(t, v.access.TaskID, replacement)
	})

	t.Run("SupersededOrderIsRefused", func(t *testing.T) {
		v := refresh(t, config.RefreshReviewNone)
		toVerify(t, v.access.TaskID)
		next := verifyOrderAtHead(t, x, v, rebased)
		command := next.command(seal(t, &next, "succeeded"))
		requireOK(t, st.AdvanceTaskRefreshHead(ctx, v.access.TaskID, replacement))
		if _, err := st.ApplyVerification(next.ctx, command); err == nil {
			t.Fatal("a superseded verify order rebound the approval")
		}
		task := current(t, v.access.TaskID)
		if !task.ApprovalStale || task.ApprovedHeadSHA != v.revisions[0].SHA || len(skips(t, task.ID)) != 0 {
			t.Fatalf("refused seal changed the approval: %+v", task)
		}
	})
}
