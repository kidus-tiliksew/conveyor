package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// mergeFailedWriteStore fails the merge.failed append, as a store outage would.
type mergeFailedWriteStore struct{ store.Store }

var errMergeFailedWrite = errors.New("merge.failed write lost")

func (s mergeFailedWriteStore) AppendEvent(ctx context.Context, event core.Event) error {
	if event.Kind == "merge.failed" {
		return errMergeFailedWrite
	}
	return s.Store.AppendEvent(ctx, event)
}

// A merge of a pull request the forge reports in a state other than mergeable
// returns the pull_request_not_mergeable refusal on both merge acts. It states
// what the forge reported, that Conveyor did not merge, and the task status
// read with the real task ID. It wraps the recorded ineligible error, and the
// merge.failed event keeps its reason and text (req-refusal-next-step AC-1.1,
// AC-1.3, AC-1.5; DEC-184(1); feature-refusal-next-step change 1).
func TestMergeNotMergeableIsARefusal(t *testing.T) {
	for name, act := range approvedMergeActs {
		t.Run(name, func(t *testing.T) {
			ctx, st, task, d, forge := uncertainMergeFixture(t, "refusal-"+name, uncertainHead, nil)
			forge.before.Mergeable = "BLOCKED"
			err := act(ctx, d, task)
			var refusal *core.Refusal
			if !errors.As(err, &refusal) {
				t.Fatalf("err=%v, want a refusal", err)
			}
			want := core.RefusalBody{
				Error:     PullRequestNotMergeableCode,
				Message:   "The forge reports BLOCKED for pull request acme/app#12.",
				Unchanged: "Conveyor did not merge the pull request.",
				NextStep: &core.RefusalStep{
					Actor: core.RefusalThisAgent, Text: "Read the task status.",
					Tool: `get_task_status({"task_id":"` + task.ID + `"})`, Command: "conveyor task status " + task.ID,
				},
			}
			if got := refusal.Body(); got.Error != want.Error || got.Message != want.Message || got.Unchanged != want.Unchanged || got.NextStep == nil || *got.NextStep != *want.NextStep {
				t.Fatalf("refusal=%+v step=%+v", got, got.NextStep)
			}
			if err.Error() != want.Message || !errors.Is(err, errMergeIneligible) || !MergeRouteRefusal(err) || forge.requests != 0 {
				t.Fatalf("err=%q ineligible=%t route=%t requests=%d", err, errors.Is(err, errMergeIneligible), MergeRouteRefusal(err), forge.requests)
			}
			payload := lastPayload(t, st, ctx, task.ID, "merge.failed")
			if payload["reason_code"] != "pull_request_not_mergeable" || payload["error"] != "pull request acme/app#12 is not mergeable (BLOCKED); update the branch or resolve required checks and retry" {
				t.Fatalf("merge.failed=%v", payload)
			}
		})
	}
}

// A failed merge.failed write stays a store failure, never a refusal, and the
// UNKNOWN and CONFLICTING states keep their own answers.
func TestMergeNotMergeableRefusalBoundaries(t *testing.T) {
	ctx, st, task, d, forge := uncertainMergeFixture(t, "refusal-write", uncertainHead, nil)
	d.Store = mergeFailedWriteStore{st}
	forge.before.Mergeable = "BLOCKED"
	err := approvedMergeActs["automatic"](ctx, d, task)
	var refusal *core.Refusal
	if err == nil || errors.As(err, &refusal) || errors.Is(err, errMergeIneligible) || !errors.Is(err, errMergeFailedWrite) {
		t.Fatalf("failed event write: err=%v", err)
	}

	ctx, _, task, d, forge = uncertainMergeFixture(t, "refusal-unknown", uncertainHead, nil)
	forge.before.Mergeable = "UNKNOWN"
	err = approvedMergeActs["operator"](ctx, d, task)
	if !errors.Is(err, ErrMergeReadinessPending) || errors.As(err, &refusal) {
		t.Fatalf("unknown: err=%v", err)
	}

	ctx, _, task, d, forge = uncertainMergeFixture(t, "refusal-conflict", uncertainHead, nil)
	forge.before.Mergeable = "CONFLICTING"
	err = approvedMergeActs["automatic"](ctx, d, task)
	if errors.As(err, &refusal) {
		t.Fatalf("conflicting: err=%v", err)
	}

	// MergeRouteRefusal admits a refusal, but never a store failure.
	wrapped := core.NewRefusal(errors.New("cause"), "some_code", "Some message.", "Nothing changed.", nil)
	if !MergeRouteRefusal(wrapped) || MergeRouteRefusal(core.NewRefusal(store.ErrBackendOperation, "c", "m", "u", nil)) {
		t.Fatal("MergeRouteRefusal misread a refusal")
	}
	if strings.Contains(wrapped.Error(), "cause") {
		t.Fatal("a refusal's text carried its cause")
	}
}
