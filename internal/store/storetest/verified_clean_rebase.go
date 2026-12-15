package storetest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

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
	// refresh marks the fixture's approval stale at scope and routes the task
	// to verify at the new head, as dispatch does.
	refresh := func(t *testing.T, scope string) verificationFixture {
		t.Helper()
		v := sealedVerifyFixtureTask(t, x, func(task *core.Task) { task.SetupContract.MaxBounces = 3 })
		requireOK(t, st.BindTaskApproval(ctx, v.access.TaskID, v.revisions[0].SHA))
		changed, err := st.MarkTaskApprovalStale(ctx, v.access.TaskID, v.revisions[0].SHA, rebased, scope, "head-changed")
		requireOK(t, err)
		if !changed {
			t.Fatal("the new head did not stale the approval")
		}
		return v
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
		if len(got) != 1 || got[0]["reason_code"] != store.RefreshSkipCleanRebase || got[0]["approved_head"] != approved || got[0]["new_head"] != rebased {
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
		fault := errors.New("injected queue fault")
		_, err := st.ApplyVerification(store.WithVerificationFault(next.ctx, func(step string) error {
			if step == "queue" {
				return fault
			}
			return nil
		}), next.command(seal(t, &next, "succeeded")))
		if err == nil {
			t.Fatal("the injected fault was ignored")
		}
		after := current(t, v.access.TaskID)
		if after.State != before.State || !after.ApprovalStale || after.ApprovedHeadSHA != before.ApprovedHeadSHA || after.RefreshReviewScope != config.RefreshReviewNone || len(skips(t, after.ID)) != 0 {
			t.Fatalf("a failed seal left part of the rebind: %+v", after)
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
