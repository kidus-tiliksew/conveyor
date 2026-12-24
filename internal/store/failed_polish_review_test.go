package store

import (
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestFailedPolishResolution(t *testing.T) {
	t.Run("Mixed", func(t *testing.T) {
		aggregate := aggregateReviewRound(2, []completedReview{
			{ReviewWorkOrderID: "one", Verdict: "approve", ReviewRound: 2, ReviewSeat: 1, ReviewedCommitSHA: "h1", Feedback: "first"},
			{ReviewWorkOrderID: "two", Verdict: "approve", ReviewRound: 2, ReviewSeat: 2, ReviewedCommitSHA: "h2", Feedback: "second"},
		})
		got := FailedPolishResolution("the check failed", RoundVerdict{aggregate.Verdict, aggregate.ReasonCode, aggregate.Summary, aggregate.Feedback, aggregate.ApprovedHeadSHA})
		if want := "Verification failed: the check failed\nReview: Seat 1 (, ): first\nSeat 2 (, ): second"; got.Verdict != "changes_requested" || got.ReasonCode != "review_head_mismatch" || got.ApprovedHeadSHA != "" || got.Feedback != want {
			t.Fatalf("resolution=%+v, want the mismatch reason and %q", got, want)
		}
		round := func(reason string) []core.Event {
			return []core.Event{{Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{"review_round": 2, "verdict": got.Verdict, "reason_code": reason,
				"reviews": []map[string]any{{"review_work_order_id": "one", "review_seat": 1, "reviewed_commit_sha": "h1", "verdict": "approve"}}})}}
		}
		if head, ok := JudgedHead(round(got.ReasonCode), nil); ok {
			t.Fatalf("a mismatched round judged %q", head)
		}
		if head, ok := JudgedHead(round(FailedPolishReasonCode), nil); !ok || head != "h1" {
			t.Fatalf("a round that ended on the failure judged %q ok=%t, want h1", head, ok)
		}
	})

	t.Run("Selection", func(t *testing.T) {
		at := time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)
		task := core.Task{ID: "task", NextStage: core.StageReview, ReviewedHeadSHA: "h", PolishHeadSHA: "h", PolishFallbackDelta: true}
		task.SetupContract.VerifyStage = true
		failure := core.WorkOrder{ID: "verify-2", TaskID: "task", Stage: core.StageVerify, State: core.WorkOrderCompleted, HeadSHA: "h", CreatedAt: at, UpdatedAt: at, PolishFailureReviewEnabled: true, FailedPolishContextID: "failed", FailedPolishFeedback: "text"}
		success := func(id string, created, updated time.Time) core.WorkOrder {
			return core.WorkOrder{ID: id, TaskID: "task", Stage: core.StageVerify, State: core.WorkOrderCompleted, HeadSHA: "h", CreatedAt: created, UpdatedAt: updated, VerificationContextID: "passed-" + id}
		}
		submission := core.WorkOrder{ID: "implement-3", TaskID: "task", Stage: core.StageImplement, State: core.WorkOrderSubmitted, HeadSHA: "h", CreatedAt: at.Add(time.Second)}
		changed := func(edit func(*core.WorkOrder)) core.WorkOrder {
			order := failure
			edit(&order)
			return order
		}
		missing := changed(func(o *core.WorkOrder) { o.FailedPolishContextID = "" })
		const none, recorded, unrecorded = core.NoPolishFailure, core.PolishFailureRecorded, core.PolishFailureUnrecorded
		for _, tc := range []struct {
			name   string
			task   func(*core.Task)
			orders []core.WorkOrder
			failed core.PolishFailure
			cited  string
		}{
			{"failure alone", nil, []core.WorkOrder{failure}, recorded, "failed"},
			{"earlier success, also when usage touched it later", nil, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at.Add(time.Hour)), failure}, recorded, "failed"},
			{"later success", nil, []core.WorkOrder{failure, success("verify-3", at.Add(time.Hour), at.Add(time.Hour))}, none, "passed-verify-3"},
			{"same instant, larger ID passed", nil, []core.WorkOrder{success("verify-3", at, at), failure}, none, "passed-verify-3"},
			{"same instant, larger ID failed", nil, []core.WorkOrder{success("verify-1", at, at), failure}, recorded, "failed"},
			{"same stored microsecond, larger ID failed", nil, []core.WorkOrder{success("verify-1", at.Add(900*time.Nanosecond), at), failure}, recorded, "failed"},
			{"later submission of the same commit", nil, []core.WorkOrder{failure, submission}, none, ""},
			{"order without the creation mark", nil, []core.WorkOrder{changed(func(o *core.WorkOrder) { o.PolishFailureReviewEnabled = false })}, none, ""},
			{"order without its context", nil, []core.WorkOrder{changed(func(o *core.WorkOrder) { o.FailedPolishContextID = "" })}, unrecorded, ""},
			{"order without its context beside an earlier success", nil, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at.Add(time.Hour)), missing}, unrecorded, ""},
			{"order without its context, verification turned off", func(task *core.Task) { task.SetupContract.VerifyStage = false }, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at), missing}, unrecorded, ""},
			{"order without its context, later success", nil, []core.WorkOrder{missing, success("verify-3", at.Add(time.Hour), at.Add(time.Hour))}, none, "passed-verify-3"},
			{"marked order that passed", nil, []core.WorkOrder{changed(func(o *core.WorkOrder) { o.FailedPolishContextID, o.VerificationContextID = "", "passed-itself" })}, none, "passed-itself"},
			{"order without its context, later submission", nil, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at), missing, submission}, none, "passed-verify-1"},
			{"order without its context, task back at implementation", func(task *core.Task) { task.NextStage = core.StageImplement }, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at), missing}, none, "passed-verify-1"},
			{"order without the mark or its context, earlier success", nil, []core.WorkOrder{success("verify-1", at.Add(-time.Hour), at), changed(func(o *core.WorkOrder) { o.PolishFailureReviewEnabled, o.FailedPolishContextID = false, "" })}, none, "passed-verify-1"},
			{"order of another commit", nil, []core.WorkOrder{changed(func(o *core.WorkOrder) { o.HeadSHA = "other" })}, none, ""},
			{"order of another task", nil, []core.WorkOrder{changed(func(o *core.WorkOrder) { o.TaskID = "other" })}, none, ""},
			{"moved head", func(task *core.Task) { task.ReviewedHeadSHA = "moved" }, []core.WorkOrder{failure}, none, ""},
			{"active polish pass", func(task *core.Task) { task.PolishFastCloseActive = true }, []core.WorkOrder{failure}, none, ""},
			{"no polish pass", func(task *core.Task) { task.PolishFallbackDelta = false }, []core.WorkOrder{failure}, none, ""},
			{"back at verification", func(task *core.Task) { task.NextStage = core.StageVerify }, []core.WorkOrder{failure}, none, ""},
			{"parked with a return to review", func(task *core.Task) { task.NextStage, task.RecoveryStage = "", core.StageReview }, []core.WorkOrder{failure}, recorded, "failed"},
			{"verification turned off", func(task *core.Task) { task.SetupContract.VerifyStage = false }, []core.WorkOrder{failure}, recorded, "failed"},
		} {
			current := task
			if tc.task != nil {
				tc.task(&current)
			}
			if _, failure := core.FailedPolishVerifyOrder(current, tc.orders); failure != tc.failed {
				t.Errorf("%s: failure=%d, want %d", tc.name, failure, tc.failed)
			}
			if got, failure := ReviewRoundBindingFor(current, tc.orders); failure != tc.failed || got.ContextID != tc.cited || (got.FailedPolishContextID != "") != (tc.failed == recorded) {
				t.Errorf("%s: binding=%+v failure=%d, want context %q", tc.name, got, failure, tc.cited)
			}
			passed := tc.failed == none && (tc.cited != "" || !current.SetupContract.VerifyStage)
			if got := core.VerifyReviewReady(current, tc.orders); got != passed {
				t.Errorf("%s: ready for approval=%t, want %t", tc.name, got, passed)
			}
			if got := core.ReviewRoundReady(current, tc.orders); got != (passed || tc.failed == recorded) {
				t.Errorf("%s: ready for review=%t, want %t", tc.name, got, passed || tc.failed == recorded)
			}
		}
	})

	t.Run("LimitText", func(t *testing.T) {
		limit := func(failure, review string) string {
			return failedPolishEscalationFeedback(failure, review)
		}
		short, long := strings.Repeat("s", 40), strings.Repeat("l", 900)
		for _, tc := range []struct {
			name            string
			failure, review string
			runes           int
			s, l            int
		}{
			{"both short", short, short, 21 + 9 + 80, 80, 0},
			{"short failure leaves its room", short, long, 512, 40, 512 - 30 - 40 - 3},
			{"short review leaves its room", long, short, 512, 40, 512 - 30 - 40 - 3},
			{"failure alone", long, "", 512, 0, 512 - 21 - 3},
		} {
			got := limit(tc.failure, tc.review)
			body := strings.TrimPrefix(got, failedPolishFailureLabel)
			if len([]rune(got)) != tc.runes || strings.Count(body, "ss") < tc.s/2-1 || strings.Count(got, "l")-strings.Count(failedPolishFailureLabel, "l") != tc.l {
				t.Errorf("%s: %d runes, %d of the long text: %q", tc.name, len([]rune(got)), strings.Count(got, "l")-1, got)
			}
		}
	})
}
