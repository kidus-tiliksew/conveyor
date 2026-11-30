package reports

import (
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The states of a fix status (component-feedback-reports invariant 30;
// req-production-feedback AC-8.1).
const (
	FixNotLiveYet     = "not_live_yet"
	FixQuietSinceLive = "quiet_since_live"
	FixCameBack       = "came_back"
	FixUnknown        = "unknown"
	// FixNoEnvironment is the state of a reply message, which has no
	// environment, so Conveyor follows it no further than the merge
	// (component-feedback-reports invariant 37; req-production-feedback
	// AC-8.5).
	FixNoEnvironment = "no_environment"
)

// FixStatus is the served fix status of a report that has a fix task.
// LiveSince is set only for quiet_since_live, and Reason only for unknown.
// Pending is true exactly while Reason is pending.
type FixStatus struct {
	State     string     `json:"state"`
	FixMerged bool       `json:"fix_merged"`
	LiveSince *time.Time `json:"live_since,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Pending   bool       `json:"pending"`
}

// FixStatusInput is everything the status function reads, all from stored
// records. Merged is whether the fix task is merged. Live is the fix task's
// status in the report's environment, or nil when it has none there, and
// LivePending is true when that status is left out because an answer is not
// stored yet (component-production-feedback invariants 16 and 20). Check is
// the kept answer or reason of the fix check for the report's latest entry,
// its fix task, and the merge commit (store.FeedbackFixLookup), or nil.
type FixStatusInput struct {
	Report      store.FeedbackReport
	Merged      bool
	Live        *feedback.TaskStatus
	LivePending bool
	Check       *store.FeedbackFixCheckEntry
}

// DeriveFixStatus is the one function of component-feedback-reports
// invariant 30. It does no I/O. A report with no fix task has no status. A
// reply message with a fix task has the state no_environment, the merge
// fact as fix_merged, and pending false, and reads no live status and no
// check (invariant 37). For any other report the state is the first of these
// that holds:
//
//  1. not_live_yet with fix_merged false: the fix task is not merged. A fix
//     task closed without merging stays here.
//  2. came_back: the answer for the latest entry is that its commit contains
//     the fix.
//  3. unknown with reason pending: the fix task's status in the report's
//     environment is left out because an answer is not stored yet.
//  4. not_live_yet with fix_merged true: the fix task is not live there. An
//     archived environment, one that is not relevant to the fix task, and a
//     merge event with no full commit ID give no status, so they count as not
//     live.
//  5. quiet_since_live: the fix is live there and the answer is that the
//     latest entry's commit does not contain it, with the task's live_since.
//  6. unknown: the fix is live there and the latest entry has no answer. The
//     reason is the kept reason, no_commit when the entry states no commit
//     and no version, or pending.
func DeriveFixStatus(in FixStatusInput) *FixStatus {
	if in.Report.FixTaskID == "" {
		return nil
	}
	if in.Report.IsReplyMessage() {
		return &FixStatus{State: FixNoEnvironment, FixMerged: in.Merged}
	}
	if !in.Merged {
		return &FixStatus{State: FixNotLiveYet}
	}
	answer, reason := "", ""
	if in.Check != nil {
		answer, reason = in.Check.Answer, in.Check.Reason
	}
	switch {
	case answer == store.FeedbackFixContains:
		return &FixStatus{State: FixCameBack, FixMerged: true}
	case in.LivePending:
		return &FixStatus{State: FixUnknown, FixMerged: true, Reason: store.FeedbackReasonPending, Pending: true}
	case in.Live == nil || in.Live.Status != feedback.StatusLive:
		return &FixStatus{State: FixNotLiveYet, FixMerged: true}
	case answer == store.FeedbackFixDoesNotContain:
		status := &FixStatus{State: FixQuietSinceLive, FixMerged: true}
		if in.Live.LiveSince != nil {
			at := in.Live.LiveSince.UTC()
			status.LiveSince = &at
		}
		return status
	case reason != "":
		return &FixStatus{State: FixUnknown, FixMerged: true, Reason: reason}
	case !store.FeedbackFixStated(in.Report.Latest):
		return &FixStatus{State: FixUnknown, FixMerged: true, Reason: store.FeedbackFixReasonNoCommit}
	}
	return &FixStatus{State: FixUnknown, FixMerged: true, Reason: store.FeedbackReasonPending, Pending: true}
}
