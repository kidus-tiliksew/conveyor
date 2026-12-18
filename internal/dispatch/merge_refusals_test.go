package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	github "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// Every converted merge refusal carries its code, a message with no ID, what
// the act did not do, and a next step with its actor; the earlier error stays
// the wrapped cause, so errors.Is and errors.As keep their result
// (req-refusal-next-step AC-1.1, AC-1.2, AC-1.3, AC-1.5; DEC-184(1)).
func TestMergeRefusalTable(t *testing.T) {
	status := *core.StatusStep("t-1", core.RefusalOperator)
	stale := &ErrGateMergeNotReady{State: "STALE"}
	started := &ErrGateMergeNotReady{State: "STALE", Refresh: GateRefreshStarted}
	skipped := &ErrGateMergeNotReady{State: "STALE", Refresh: GateRefreshSkipped}
	unknown := &ErrGateMergeNotReady{State: "UNKNOWN"}
	held := fmt.Errorf("%w: head h has failed checks", ErrCheckStatusHeld)
	retryAt := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		refusal   error
		cause     error
		code      string
		actor     core.RefusalActor
		unchanged string
		step      *core.RefusalStep
	}{
		{"stale passive", GateNotReadyRefusal(stale, "t-1", MergeActMerge), stale, MergeHeadChangedCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"stale review started", GateNotReadyRefusal(started, "t-1", MergeActMerge), started, MergeReviewStartedCode, core.RefusalFactory, mergeUnchangedStale, nil},
		{"stale approve started", GateNotReadyRefusal(started, "t-1", MergeActApprove), started, MergeReviewStartedCode, core.RefusalFactory, mergeUnchangedStale, nil},
		{"stale clean update", GateNotReadyRefusal(skipped, "t-1", MergeActMerge), skipped, MergeReviewUpdatedCode, core.RefusalOperator, mergeUnchangedStale, &status},
		{"conflicting", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "CONFLICTING"}, "t-1", MergeActMerge), nil, MergeConflictingCode, core.RefusalOperator, mergeUnchangedMerge, nil},
		{"unknown", GateNotReadyRefusal(unknown, "t-1", MergeActMerge), unknown, MergeReadinessUnknownCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"unknown repo", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownRepoUnavailable}, "t-1", MergeActMerge), nil, MergeRepoUnavailableCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"unknown pr", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownPRUnreadable}, "t-1", MergeActApprove), nil, MergePRUnreadableCode, core.RefusalOperator, mergeUnchangedApproval, &status},
		{"unknown fix", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownFixPending}, "t-1", MergeActMerge), nil, MergeFixPendingCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"unknown head", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "UNKNOWN", Cause: GateUnknownHeadMissing}, "t-1", MergeActMerge), nil, MergeHeadMissingCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"merged head mismatch", GateNotReadyRefusal(&ErrGateMergeNotReady{State: "MERGED_HEAD_MISMATCH"}, "t-1", MergeActMerge), nil, MergeMergedHeadMismatchCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"approval not recorded", ApprovalNotRecorded(unknown, "t-1"), unknown, ApprovalNotRecordedCode, core.RefusalOperator, mergeUnchangedApproval, &status},
		{"approval review started", ApprovalNotRecorded(started, "t-1"), started, ApprovalNotRecordedCode, core.RefusalFactory, mergeUnchangedStale, nil},
		{"unsupported repository", mergeFailureRefusal("unsupported_repository", "t-1", ineligibleMerge(errors.New("no GitHub"))), errMergeIneligible, MergeUnsupportedRepoCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"missing pr", mergeFailureRefusal("missing_pull_request", "t-1", store.Refusef("no pull request")), store.ErrRefusal, MergeMissingPRCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"lookup failed", mergeFailureRefusal("pull_request_lookup_failed", "t-1", store.Refusef("lookup")), store.ErrRefusal, MergeLookupFailedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"pr closed", mergeFailureRefusal("pull_request_not_open", "t-1", ineligibleMerge(errors.New("closed"))), errMergeIneligible, MergePRClosedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"forge refused", mergeFailureRefusal("forge_merge_failed", "t-1", store.Refusef("refused")), store.ErrRefusal, MergeForgeRefusedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"verification failed", mergeFailureRefusal("merge_verification_failed", "t-1", store.Refusef("verify")), store.ErrRefusal, MergeVerificationFailedCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"unconfirmed", mergeFailureRefusal("merge_unconfirmed", "t-1", fmt.Errorf("%w: x", ErrGateMergeUnconfirmed)), ErrGateMergeUnconfirmed, MergeUnconfirmedCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"crate update failed", mergeFailureRefusal("branch_update_failed", "t-1", store.Refusef("update")), store.ErrRefusal, MergeCrateUpdateFailedCode, core.RefusalOperator, mergeUnchangedMerge, nil},
		{"invalid author", mergeFailureRefusal("merge_author_unavailable", "t-1", store.Refusef("author")), store.ErrRefusal, MergeInvalidAuthorCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"not approved", notApprovedRefusal(ineligibleMerge(errors.New("x")), "t-1"), errMergeIneligible, MergeNotApprovedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"no review", noReviewRefusal(ineligibleMerge(errors.New("x")), "t-1"), errMergeIneligible, MergeNoReviewCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"crate update pending", crateUpdatePendingRefusal(fmt.Errorf("x: %w", ErrMergeReadinessPending)), ErrMergeReadinessPending, MergeCrateUpdatePendingCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"checks failed", checkHoldRefusal(held, "t-1", false, []github.Check{{Name: "build"}}), ErrCheckStatusHeld, MergeChecksFailedCode, core.RefusalOperator, mergeUnchangedMerge, nil},
		{"checks stuck", checkHoldRefusal(held, "t-1", true, nil), ErrCheckStatusHeld, MergeChecksStuckCode, core.RefusalOperator, mergeUnchangedMerge, nil},
		{"checks permission", checkPermissionRefusal(held), ErrCheckStatusHeld, MergeChecksPermissionCode, core.RefusalOperator, mergeUnchangedMerge, nil},
		{"checks pending", checkPendingRefusal(fmt.Errorf("%w", ErrCheckStatusPending)), ErrCheckStatusPending, MergeChecksPendingCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"checks unread", checkUnreadRefusal(fmt.Errorf("%w", ErrCheckStatusUnread)), ErrCheckStatusUnread, MergeChecksUnreadCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"checks read hold", checkReadHoldRefusal(fmt.Errorf("%w", ErrCheckStatusUnread), "t-1", []github.Check{{Name: "build"}}), ErrCheckStatusUnread, MergeChecksReadHoldCode, core.RefusalOperator, mergeUnchangedMerge,
			&core.RefusalStep{Actor: core.RefusalOperator, Text: "Check build on GitHub, or merge past the hold from the merge card.", Command: "conveyor task status t-1"}},
		{"route fix pending", MergeRouteRefusalFor(fmt.Errorf("%w: o", ErrConflictFixPending), "t-1", MergeActMerge), ErrConflictFixPending, MergeFixPendingCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"route not conflicting", MergeRouteRefusalFor(ErrPullRequestNotConflicting, "t-1", MergeActConflictFix), ErrPullRequestNotConflicting, MergeNotConflictingCode, core.RefusalOperator, mergeUnchangedConflictFix, &status},
		{"route fix not dispatched", MergeRouteRefusalFor(ErrConflictFixNotDispatched, "t-1", MergeActConflictFix), ErrConflictFixNotDispatched, MergeFixNotDispatchedCode, core.RefusalOperator, mergeUnchangedConflictFix, &status},
		{"route head missing", MergeRouteRefusalFor(ErrReviewedHeadUnavailable, "t-1", MergeActApprove), ErrReviewedHeadUnavailable, MergeHeadMissingCode, core.RefusalOperator, mergeUnchangedApproval, &status},
		{"route readiness pending", MergeRouteRefusalFor(ErrMergeReadinessPending, "t-1", MergeActMerge), ErrMergeReadinessPending, MergeReadinessPendingCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"route forge refused", MergeRouteRefusalFor(fmt.Errorf("%w: x", ErrGateMergeRefused), "t-1", MergeActMerge), ErrGateMergeRefused, MergeForgeRefusedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"not confirmed", MergeNotConfirmedRefusal("t-1"), ErrGateMergeUnconfirmed, MergeUnconfirmedCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		// Review round 1: the remaining merge and conflict-fix causes, and the
		// four uncertain merge causes.
		{"merge not approved", MergeNotApprovedRefusal(errors.New("task is not approved for merge"), "t-1"), nil, MergeNotApprovedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"stale reconciliation", staleReconciliationRefusal(ineligibleMerge(errors.New("stale")), "t-1"), errMergeIneligible, MergeStaleReconciliationCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"observed head mismatch", observedHeadMismatchRefusal(ineligibleMerge(errors.New("head")), "t-1"), errMergeIneligible, MergeMergedHeadMismatchCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"head changed, review started", headChangedRefreshRefusal(ineligibleMerge(errors.New("refresh review dispatched"))), errMergeIneligible, MergeHeadChangedCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"approval changed", approvalChangedRefusal(ineligibleMerge(errors.New("no longer approved")), "t-1"), errMergeIneligible, MergeApprovalChangedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"conflict fix dispatched", conflictFixDispatchedRefusal(store.Refusef("dispatched")), store.ErrRefusal, MergeFixDispatchedCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"conflict fix exhausted", conflictFixBlockedRefusal(store.Refusef("budget exhausted"), "t-1", false, time.Time{}), store.ErrRefusal, MergeFixBlockedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"conflict fix backing off", conflictFixBlockedRefusal(store.Refusef("backing off"), "t-1", false, retryAt), store.ErrRefusal, MergeFixBlockedCode, core.RefusalFactory, mergeUnchangedMerge, nil},
		{"conflict fix recovery blocked", conflictFixBlockedRefusal(store.Refusef("recovery blocked"), "t-1", true, time.Time{}), store.ErrRefusal, MergeFixNotDispatchedCode, core.RefusalOperator, mergeUnchangedMerge, &status},
		{"uncertain read failed", mergeFailureRefusal("merge_unconfirmed", "t-1", uncertain(uncertainReadFailed, store.Refusef("read"))), store.ErrRefusal, MergeConfirmationUnreadCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"uncertain not merged", mergeFailureRefusal("merge_unconfirmed", "t-1", uncertain(uncertainNotMerged, store.Refusef("not merged"))), store.ErrRefusal, MergeUnconfirmedCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"uncertain head mismatch", mergeFailureRefusal("merge_verification_failed", "t-1", uncertain(uncertainHeadMismatch, store.Refusef("head"))), store.ErrRefusal, MergeMergedHeadMismatchCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
		{"uncertain commit missing", mergeFailureRefusal("merge_verification_failed", "t-1", uncertain(uncertainCommitMissing, fmt.Errorf("%w: commit", ErrGateMergeUnconfirmed))), ErrGateMergeUnconfirmed, MergeCommitMissingCode, core.RefusalOperator, mergeUnchangedUncertain, &status},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var refusal *core.Refusal
			if !errors.As(tc.refusal, &refusal) {
				t.Fatalf("no typed refusal: %v", tc.refusal)
			}
			logRefusalRow(t, tc.name, refusal.Body())
			if refusal.Code != tc.code || refusal.Unchanged != tc.unchanged || refusal.NextStep == nil || refusal.NextStep.Actor != tc.actor {
				t.Fatalf("refusal = %+v step=%+v", refusal, refusal.NextStep)
			}
			if tc.step != nil && *refusal.NextStep != *tc.step {
				t.Fatalf("step = %+v, want %+v", refusal.NextStep, tc.step)
			}
			if tc.cause != nil && !errors.Is(tc.refusal, tc.cause) {
				t.Fatalf("errors.Is lost %v", tc.cause)
			}
			if !MergeRouteRefusal(tc.refusal) || strings.Contains(refusal.Message, "t-1") || strings.TrimSpace(refusal.NextStep.Text) == "" {
				t.Fatalf("refusal %+v is not a route refusal or names an ID in its message", refusal)
			}
			if _, ok := core.ParseRefusalBody(mustJSON(t, refusal.Body())); !ok {
				t.Fatalf("body %+v does not parse", refusal.Body())
			}
		})
	}
	// A scheduled conflict fix retry names its time; no other refusal does.
	var backoff *core.Refusal
	if !errors.As(conflictFixBlockedRefusal(store.Refusef("backing off"), "t-1", false, retryAt), &backoff) || backoff.NextStep.After == nil || !backoff.NextStep.After.Equal(retryAt) {
		t.Fatalf("backoff step = %+v", backoff)
	}
	// A stale refusal that started a review keeps the exact sentence of the
	// gate refresh, and a passive stale never says that a round started.
	if GateNotReadyRefusal(started, "t", MergeActMerge).Message != GateRefreshStartedMessage || strings.Contains(GateNotReadyRefusal(stale, "t", MergeActMerge).Message, "started") {
		t.Fatal("stale messages changed")
	}
	// No refusal advises another merge after an uncertain forge answer.
	for _, refusal := range []*core.Refusal{GateNotReadyRefusal(&ErrGateMergeNotReady{State: "MERGED_HEAD_MISMATCH"}, "t", MergeActMerge), MergeNotConfirmedRefusal("t")} {
		if strings.Contains(strings.ToLower(refusal.NextStep.Text), "merge again") {
			t.Fatalf("uncertain refusal advises another merge: %+v", refusal.NextStep)
		}
	}
}

// A store failure, an untyped error, an unmapped reason, and an error that
// already carries a typed refusal keep their answer (DEC-105(1)).
func TestMergeRefusalLeavesOtherErrors(t *testing.T) {
	backend := fmt.Errorf("%w: driver", store.ErrBackendOperation)
	if got := mergeFailureRefusal("forge_merge_failed", "t", backend); got != backend {
		t.Fatalf("store failure wrapped: %v", got)
	}
	plain := errors.New("plain")
	if got := mergeFailureRefusal("forge_merge_failed", "t", plain); got != plain {
		t.Fatalf("untyped error wrapped: %v", got)
	}
	ineligible := ineligibleMerge(errors.New("not mergeable"))
	if got := mergeFailureRefusal("pull_request_not_mergeable", "t", ineligible); got != ineligible {
		t.Fatalf("the merged not-mergeable cause was wrapped twice: %v", got)
	}
	typed := core.NewRefusal(store.ErrRefusal, "c", "M.", "U.", nil)
	if got := mergeFailureRefusal("forge_merge_failed", "t", typed); got != error(typed) {
		t.Fatalf("typed refusal rewrapped: %v", got)
	}
	if MergeRouteRefusalFor(backend, "t", MergeActMerge) != nil || MergeRouteRefusalFor(store.ErrDispatchJobConflict, "t", MergeActMerge) != nil {
		t.Fatal("route refusal built for a store failure or an unmapped refusal")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// logRefusalRow logs one refusal table row as JSON, so a run with -v prints
// every row's code, message, unchanged text, and step for comparison across
// changes.
func logRefusalRow(t *testing.T, name string, body any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	t.Logf("REFUSAL-ROW %s %s", name, raw)
}

// refusalCause is the text of the error that the typed refusal in err's chain
// wraps: the diagnostic the cause kept.
func refusalCause(err error) string {
	var refusal *core.Refusal
	if errors.As(err, &refusal) && refusal.Unwrap() != nil {
		return refusal.Unwrap().Error()
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
