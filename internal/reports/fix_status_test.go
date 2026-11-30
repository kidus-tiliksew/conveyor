package reports

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDeriveFixStatus covers every state and every reason of the status
// function, in the order of component-feedback-reports invariant 30
// (req-production-feedback AC-8.1).
func TestDeriveFixStatus(t *testing.T) {
	liveSince := time.Date(2026, 11, 25, 12, 0, 0, 123456000, time.UTC)
	live := &feedback.TaskStatus{Status: feedback.StatusLive, LiveSince: &liveSince}
	notLive := &feedback.TaskStatus{Status: feedback.StatusNotLiveYet}
	noLonger := &feedback.TaskStatus{Status: feedback.StatusNoLongerLive}
	unknownLive := &feedback.TaskStatus{Status: feedback.StatusUnknown}
	stated := store.FeedbackReport{FixTaskID: "fix-1", Latest: store.FeedbackReportVersion{Commit: "abcdef0"}}
	bare := store.FeedbackReport{FixTaskID: "fix-1"}
	versionOnly := store.FeedbackReport{FixTaskID: "fix-1", Latest: store.FeedbackReportVersion{Version: "1.2.3"}}
	answer := func(value string) *store.FeedbackFixCheckEntry { return &store.FeedbackFixCheckEntry{Answer: value} }
	reason := func(value string) *store.FeedbackFixCheckEntry { return &store.FeedbackFixCheckEntry{Reason: value} }
	pending := FixStatus{State: FixUnknown, FixMerged: true, Reason: store.FeedbackReasonPending, Pending: true}
	cases := []struct {
		name string
		in   FixStatusInput
		want *FixStatus
	}{
		{"no fix task", FixStatusInput{Report: store.FeedbackReport{}, Merged: true, Live: live, Check: answer(store.FeedbackFixContains)}, nil},
		// A fix task that is not merged, or was closed without merging,
		// wins over every answer.
		{"not merged", FixStatusInput{Report: stated}, &FixStatus{State: FixNotLiveYet}},
		{"closed without merging, with a stale answer", FixStatusInput{Report: stated, Check: answer(store.FeedbackFixContains), Live: live}, &FixStatus{State: FixNotLiveYet}},
		// came_back holds whatever live status says.
		{"contains while live", FixStatusInput{Report: stated, Merged: true, Live: live, Check: answer(store.FeedbackFixContains)}, &FixStatus{State: FixCameBack, FixMerged: true}},
		{"contains while pending", FixStatusInput{Report: stated, Merged: true, LivePending: true, Check: answer(store.FeedbackFixContains)}, &FixStatus{State: FixCameBack, FixMerged: true}},
		{"contains while not live", FixStatusInput{Report: stated, Merged: true, Live: notLive, Check: answer(store.FeedbackFixContains)}, &FixStatus{State: FixCameBack, FixMerged: true}},
		// A pending live status comes before not live and every answer but
		// contains.
		{"live status pending", FixStatusInput{Report: stated, Merged: true, LivePending: true, Check: answer(store.FeedbackFixDoesNotContain)}, &pending},
		{"live status pending with a reason", FixStatusInput{Report: stated, Merged: true, LivePending: true, Check: reason(store.FeedbackReasonNoMatch)}, &pending},
		// Not live: no status in the environment (an archived or irrelevant
		// environment, or a merge event with no full commit ID), or any
		// status but live.
		{"no status in the environment", FixStatusInput{Report: stated, Merged: true, Check: answer(store.FeedbackFixDoesNotContain)}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"an archived environment gives no status", FixStatusInput{Report: stated, Merged: true, Live: nil}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"an environment not relevant to the fix task gives no status", FixStatusInput{Report: stated, Merged: true, Live: nil, LivePending: false}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"a merge event with no full commit ID gives no status and no answer", FixStatusInput{Report: stated, Merged: true}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"not live yet", FixStatusInput{Report: stated, Merged: true, Live: notLive}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"no longer live", FixStatusInput{Report: stated, Merged: true, Live: noLonger, Check: answer(store.FeedbackFixDoesNotContain)}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		{"merge commit missing from the repository", FixStatusInput{Report: stated, Merged: true, Live: unknownLive}, &FixStatus{State: FixNotLiveYet, FixMerged: true}},
		// quiet_since_live carries the task's live_since.
		{"does not contain", FixStatusInput{Report: stated, Merged: true, Live: live, Check: answer(store.FeedbackFixDoesNotContain)}, &FixStatus{State: FixQuietSinceLive, FixMerged: true, LiveSince: &liveSince}},
		// unknown carries the kept reason, no_commit, or pending.
		{"no answer yet", FixStatusInput{Report: stated, Merged: true, Live: live}, &pending},
		{"version only, no answer yet", FixStatusInput{Report: versionOnly, Merged: true, Live: live}, &pending},
		{"no commit and no version", FixStatusInput{Report: bare, Merged: true, Live: live}, &FixStatus{State: FixUnknown, FixMerged: true, Reason: store.FeedbackFixReasonNoCommit}},
	}
	for _, kept := range []string{store.FeedbackFixReasonOtherRepository, store.FeedbackReasonNoMatch, store.FeedbackReasonAmbiguous, store.FeedbackReasonNoVersionRule,
		store.FeedbackReasonRuleMismatch, store.FeedbackReasonNoRepository, store.FeedbackReasonNoGitHubApp,
		"forge_request", "forge_status", "forge_response", "forge_rate_limited", "forge_permission"} {
		cases = append(cases, struct {
			name string
			in   FixStatusInput
			want *FixStatus
		}{"reason " + kept, FixStatusInput{Report: stated, Merged: true, Live: live, Check: reason(kept)}, &FixStatus{State: FixUnknown, FixMerged: true, Reason: kept}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DeriveFixStatus(c.in)
			switch {
			case c.want == nil && got != nil:
				t.Fatalf("status=%+v, want none", got)
			case c.want == nil:
				return
			case got == nil:
				t.Fatalf("no status, want %+v", c.want)
			}
			if got.State != c.want.State || got.FixMerged != c.want.FixMerged || got.Reason != c.want.Reason || got.Pending != c.want.Pending {
				t.Fatalf("status=%+v, want %+v", got, c.want)
			}
			if (got.LiveSince == nil) != (c.want.LiveSince == nil) || (got.LiveSince != nil && !got.LiveSince.Equal(*c.want.LiveSince)) {
				t.Fatalf("live_since=%v, want %v", got.LiveSince, c.want.LiveSince)
			}
			// pending is true exactly while the reason is pending, and
			// live_since and reason belong to their states.
			if got.Pending != (got.Reason == store.FeedbackReasonPending) || (got.LiveSince != nil) != (got.State == FixQuietSinceLive) || (got.Reason != "") != (got.State == FixUnknown) {
				t.Fatalf("status=%+v breaks the member rules", got)
			}
		})
	}
}

// TestDeriveFixStatusNoEnvironment covers the state of a reply message: with
// a fix task it is no_environment with the merge fact in fix_merged, pending
// false, and no other member, whatever a check or a live status says, and
// with no fix task it has none. A watcher's report of kind message keeps the
// states of a watcher's report (component-feedback-reports invariant 37;
// req-production-feedback AC-8.5).
func TestDeriveFixStatusNoEnvironment(t *testing.T) {
	liveSince := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	live := &feedback.TaskStatus{Status: feedback.StatusLive, LiveSince: &liveSince}
	reply := store.FeedbackReport{FixTaskID: "fix-1", Kind: store.FeedbackReportMessage, MessageType: store.ReplyMessageProblem,
		Origin: store.FeedbackReportOrigin{Source: store.FeedbackSourceReplyLink, Label: "reply_link"}}
	watcherMessage := store.FeedbackReport{FixTaskID: "fix-1", Kind: store.FeedbackReportMessage, EnvironmentID: "env-prod",
		Origin: store.FeedbackReportOrigin{Source: store.FeedbackSourceReport}}
	for _, c := range []struct {
		name string
		in   FixStatusInput
		want *FixStatus
	}{
		{"no fix task", FixStatusInput{Report: store.FeedbackReport{Origin: reply.Origin}, Merged: true}, nil},
		{"not merged", FixStatusInput{Report: reply}, &FixStatus{State: FixNoEnvironment}},
		{"merged", FixStatusInput{Report: reply, Merged: true}, &FixStatus{State: FixNoEnvironment, FixMerged: true}},
		{"merged with a stale check and live status", FixStatusInput{Report: reply, Merged: true, Live: live, LivePending: true, Check: &store.FeedbackFixCheckEntry{Answer: store.FeedbackFixContains}},
			&FixStatus{State: FixNoEnvironment, FixMerged: true}},
		{"watcher message", FixStatusInput{Report: watcherMessage}, &FixStatus{State: FixNotLiveYet}},
	} {
		got := DeriveFixStatus(c.in)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Fatalf("%s: %+v, want %+v", c.name, got, c.want)
		}
		if got != nil && got.State == FixNoEnvironment {
			wire, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf(`{"state":"no_environment","fix_merged":%t,"pending":false}`, c.in.Merged); string(wire) != want {
				t.Fatalf("%s: wire %s, want %s", c.name, wire, want)
			}
		}
	}
}
