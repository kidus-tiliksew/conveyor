package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Fix check bounds (component-feedback-reports invariant 31;
// feature-production-feedback-fixes FX-1).
const (
	// FeedbackFixCheckRetry is the least time between two claimed fix
	// checks of one report.
	FeedbackFixCheckRetry = time.Minute
	// FeedbackFixCheckMaxEntries is the most answers and reasons one report
	// keeps. A save beyond it drops the oldest.
	FeedbackFixCheckMaxEntries = 10
	// FeedbackFixForgeReasonKeep is how long a reason from a forge failure
	// is kept, and no shorter than a retry time GitHub stated.
	FeedbackFixForgeReasonKeep = 10 * time.Minute
	// FeedbackFixReasonKeep is how long every other reason is kept.
	FeedbackFixReasonKeep = 24 * time.Hour
	// feedbackFixTaskIDMax bounds a stored fix task ID, as the task ID
	// columns of every backend bound it.
	feedbackFixTaskIDMax = 255
)

// The two answers of a fix check: the commit of the latest entry contains
// the fix task's merge commit, or it does not.
const (
	FeedbackFixContains       = "contains"
	FeedbackFixDoesNotContain = "does_not_contain"
)

// The reasons the fix check names itself. Every other reason is an
// unresolved reason of component-production-feedback invariant 7.
const (
	// FeedbackFixReasonNoCommit: the latest entry states no commit and no
	// version. It is derived at each read and never stored, and no check
	// runs for it.
	FeedbackFixReasonNoCommit = "no_commit"
	// FeedbackFixReasonOtherRepository: the commit resolved, but not in the
	// GitHub repository that the fix task's latest merge event records, or
	// that event records none.
	FeedbackFixReasonOtherRepository = "other_repository"
)

// The forge failure categories of the GitHub boundary
// (component-git-delivery). A reason with one of them is kept for
// FeedbackFixForgeReasonKeep and no shorter than GitHub's stated retry time.
var feedbackFixForgeReasons = []string{"forge_request", "forge_status", "forge_response", "forge_rate_limited", "forge_permission"}

// feedbackFixOtherReasons are the reasons kept for FeedbackFixReasonKeep.
var feedbackFixOtherReasons = []string{FeedbackFixReasonOtherRepository, FeedbackReasonNoMatch, FeedbackReasonAmbiguous,
	FeedbackReasonNoVersionRule, FeedbackReasonRuleMismatch, FeedbackReasonNoRepository, FeedbackReasonNoGitHubApp}

// FeedbackFixForgeReason reports whether a reason is a forge failure
// category.
func FeedbackFixForgeReason(reason string) bool {
	return slices.Contains(feedbackFixForgeReasons, reason)
}

// FeedbackFixStoredReason reports whether a reason is one a fix check
// stores: a forge failure category, other_repository, or a definitive
// unresolved reason. pending and no_commit are never stored.
func FeedbackFixStoredReason(reason string) bool {
	return FeedbackFixForgeReason(reason) || slices.Contains(feedbackFixOtherReasons, reason)
}

// FeedbackFixCheckEntry is one stored answer or reason of the fix check: for
// the stated repository, commit, and version of an entry (Stated, their
// digest), the fix task and the merge commit it was worked out for, and the
// time of the attempt that stored it. Exactly one of Answer and Reason is
// set. RetryAt is the retry time GitHub stated with a forge failure. It holds
// no report text: the stated values are kept only as their digest.
type FeedbackFixCheckEntry struct {
	Stated      string     `json:"stated"`
	FixTaskID   string     `json:"fix_task_id"`
	MergeCommit string     `json:"merge_commit"`
	Answer      string     `json:"answer,omitempty"`
	Reason      string     `json:"reason,omitempty"`
	RetryAt     *time.Time `json:"retry_at,omitempty"`
	At          time.Time  `json:"at"`
}

// FeedbackFixCheck is the stored answers and reasons of a report's fix
// check, oldest first, at most FeedbackFixCheckMaxEntries. No route or
// served read exposes it.
type FeedbackFixCheck struct {
	Entries []FeedbackFixCheckEntry `json:"entries"`
}

// FeedbackFixStated reports whether an entry states a commit or a version,
// so a fix check can answer for it.
func FeedbackFixStated(version FeedbackReportVersion) bool {
	return version.Commit != "" || version.Version != ""
}

// FeedbackFixStatedDigest identifies the stated repository, commit, and
// version of an entry: the SHA-256 of the three, each ended by a NUL. A
// stated value never holds a NUL, so two different triples never share it.
func FeedbackFixStatedDigest(version FeedbackReportVersion) string {
	sum := sha256.Sum256([]byte(version.Repository + "\x00" + version.Commit + "\x00" + version.Version + "\x00"))
	return hex.EncodeToString(sum[:])
}

// FeedbackFixKeptUntil is the time a stored entry is dropped, and false for
// an answer, which is kept for good. A forge failure is kept for ten minutes
// and no shorter than a retry time GitHub stated. Every other reason is kept
// for 24 hours.
func FeedbackFixKeptUntil(entry FeedbackFixCheckEntry) (time.Time, bool) {
	if entry.Answer != "" {
		return time.Time{}, false
	}
	if FeedbackFixForgeReason(entry.Reason) {
		until := entry.At.Add(FeedbackFixForgeReasonKeep)
		if entry.RetryAt != nil && entry.RetryAt.After(until) {
			until = *entry.RetryAt
		}
		return until, true
	}
	return entry.At.Add(FeedbackFixReasonKeep), true
}

// FeedbackFixEntryKept reports whether a stored entry is still kept at the
// exact time now: an answer always, and a reason before the time it is
// dropped.
func FeedbackFixEntryKept(entry FeedbackFixCheckEntry, now time.Time) bool {
	until, expires := FeedbackFixKeptUntil(entry)
	return !expires || now.Before(until)
}

// FeedbackFixLookup answers the kept entry for a report's latest entry, its
// fix task, and the merge commit, at the exact time now. An entry is used
// only when its stated digest, its fix task, and its merge commit all match,
// and only while it is kept. A blank or malformed merge commit matches
// nothing (component-feedback-reports invariant 31).
func FeedbackFixLookup(report FeedbackReport, mergeCommit string, now time.Time) (FeedbackFixCheckEntry, bool) {
	if report.FixCheck == nil || report.FixTaskID == "" || !FeedbackCommitID(mergeCommit) || !FeedbackFixStated(report.Latest) {
		return FeedbackFixCheckEntry{}, false
	}
	stated := FeedbackFixStatedDigest(report.Latest)
	for i := len(report.FixCheck.Entries) - 1; i >= 0; i-- {
		entry := report.FixCheck.Entries[i]
		if entry.Stated == stated && entry.FixTaskID == report.FixTaskID && entry.MergeCommit == mergeCommit && FeedbackFixEntryKept(entry, now) {
			return entry, true
		}
	}
	return FeedbackFixCheckEntry{}, false
}

// FeedbackFixCheckDue decides whether a report's fix check is due at the
// exact time now for the fix task's merge commit: the report has a fix task,
// the merge commit is a full commit ID, the latest entry states a commit or a
// version, no answer or kept reason matches it, and the time of the next
// attempt has passed. A claim and every caller that asks use this one rule
// (component-feedback-reports invariant 31).
//
// No fix check runs for a reply message (component-feedback-reports
// invariant 37).
func FeedbackFixCheckDue(report FeedbackReport, mergeCommit string, now time.Time) bool {
	if report.IsReplyMessage() || report.FixTaskID == "" || !FeedbackCommitID(mergeCommit) || !FeedbackFixStated(report.Latest) {
		return false
	}
	if _, kept := FeedbackFixLookup(report, mergeCommit, now); kept {
		return false
	}
	return report.FixCheckNextAttemptAt == nil || !now.Before(*report.FixCheckNextAttemptAt)
}

// FeedbackFixCheckNextAttempt is the next attempt time a claim at now
// stores: a minute after now, rounded up to the stored microsecond, so the
// stored time is never less than a minute after the claim.
func FeedbackFixCheckNextAttempt(now time.Time) time.Time {
	return feedbackFixStoredNoSooner(now.UTC().Add(FeedbackFixCheckRetry))
}

// FeedbackFixEntryTime is the time a saved answer or reason is stored with:
// the save's moment under the report write lock, rounded up to the stored
// microsecond, so a reason is never dropped before its full interval from
// the save.
func FeedbackFixEntryTime(at time.Time) time.Time { return feedbackFixStoredNoSooner(at) }

// feedbackFixStoredNoSooner is a time at the stored microsecond, rounded up,
// so a stored lower bound is never earlier than the exact time it bounds.
func feedbackFixStoredNoSooner(at time.Time) time.Time {
	at = at.UTC()
	if cut := EnvironmentTime(at); !cut.Equal(at) {
		return cut.Add(time.Microsecond)
	}
	return at
}

// FeedbackFixLockedTime is the time a claim or a save decides with and
// records: the caller's clock read immediately before the call plus the real
// time the backend spent from waited, at the start of the call, until it held
// the report write lock. A claim is taken, and a save stores, at that moment
// (component-feedback-reports invariant 31). A report entry is not dated this
// way: it stores its request's arrival (invariant 4). A
// call that waits for the lock therefore never decides or records a time
// older than the moment it holds the lock, as FeedbackAdmissionTime does for
// an admission. It keeps the exact time; a stored time is cut or rounded only
// when it is written.
func FeedbackFixLockedTime(now, waited time.Time) time.Time {
	return now.UTC().Add(time.Since(waited))
}

// FeedbackFixCheckClaim is one claim of a fix check: the report, and the fix
// task and its merge commit as the attempt read them before it claimed. Now
// is the attempt's clock read; a backend moves it to the moment it holds the
// report write lock (FeedbackFixLockedTime) before it decides or records.
type FeedbackFixCheckClaim struct {
	ReportID    string
	FixTaskID   string
	MergeCommit string
	Now         time.Time
}

// FeedbackFixCheckClaimable decides a claim under the report write lock:
// the report still names the claim's fix task and the check is due at the
// claim's exact time (FeedbackFixCheckDue).
func FeedbackFixCheckClaimable(report FeedbackReport, claim FeedbackFixCheckClaim) bool {
	return claim.FixTaskID != "" && report.FixTaskID == claim.FixTaskID && FeedbackFixCheckDue(report, claim.MergeCommit, claim.Now)
}

// FeedbackFixCheckSave is one answer or reason to save: the stated values,
// the fix task, and the merge commit the attempt began with, the result, and
// the attempt's time.
type FeedbackFixCheckSave struct {
	ReportID    string
	Latest      FeedbackReportVersion
	FixTaskID   string
	MergeCommit string
	Answer      string
	Reason      string
	RetryAt     *time.Time
	At          time.Time
}

// NormalizeFeedbackFixCheckSave checks a save before a backend takes a lock
// and answers the entry it stores, its times cut to the stored precision.
func NormalizeFeedbackFixCheckSave(save FeedbackFixCheckSave) (FeedbackFixCheckEntry, error) {
	if save.ReportID == "" || save.At.IsZero() || !FeedbackFixStated(save.Latest) {
		return FeedbackFixCheckEntry{}, fmt.Errorf("a fix check save needs a report, an entry that states a commit or a version, and its time")
	}
	entry := FeedbackFixCheckEntry{Stated: FeedbackFixStatedDigest(save.Latest), FixTaskID: save.FixTaskID, MergeCommit: save.MergeCommit,
		Answer: save.Answer, Reason: save.Reason, At: FeedbackFixEntryTime(save.At)}
	if save.RetryAt != nil && !save.RetryAt.IsZero() {
		// GitHub's retry time is a lower bound: it is rounded up to the
		// stored microsecond, so the reason is never dropped before it.
		at := feedbackFixStoredNoSooner(*save.RetryAt)
		entry.RetryAt = &at
	}
	if _, ok := checkFeedbackFixCheckEntry(entry); !ok {
		return FeedbackFixCheckEntry{}, fmt.Errorf("a fix check save needs a fix task, a full merge commit, and exactly one answer or stored reason")
	}
	return entry, nil
}

// FeedbackFixSaveHolds decides, under the report write lock, whether a save
// still applies: the report's latest entry states the values the attempt
// began with, it still names the attempt's fix task, and that task is merged
// with the attempt's merge commit as its latest merge event's commit, read by
// the backend in the same transaction. Otherwise the save writes nothing, so
// an entry, an act, or a merge that arrives while the attempt runs is never
// overwritten (component-feedback-reports invariant 31).
func FeedbackFixSaveHolds(report FeedbackReport, save FeedbackFixCheckSave, merged bool, currentMergeCommit string) bool {
	return report.Latest == save.Latest && report.FixTaskID != "" && report.FixTaskID == save.FixTaskID &&
		merged && FeedbackCommitID(currentMergeCommit) && currentMergeCommit == save.MergeCommit
}

// FeedbackFixSaveWrite is what one save writes, as PlanFeedbackFixCheckSave
// plans it. Nothing is written when Applied is false.
type FeedbackFixSaveWrite struct {
	// Applied is FeedbackFixSaveHolds: the save still applies to the report.
	Applied bool
	// Changed is true when the stored check changed, and Check is then the
	// check to store.
	Changed bool
	Check   FeedbackFixCheck
	// Returned is true when the save stored the answer that returns the
	// report to the Inbox (invariant 32). Report then holds InInbox true and
	// CameBackAt, and Event is the one came_back event of the return.
	Returned bool
	Report   FeedbackReport
	Event    core.Event
}

// PlanFeedbackFixCheckSave plans one save under the report write lock, from
// the report as the transaction read it, the fix task's merge facts read in
// the same transaction, the checked entry with its stored time, and the
// save's moment at. Every backend writes exactly this plan.
//
//   - A save for stated values that are no longer the latest, for another fix
//     task, or for another merge commit writes nothing (FeedbackFixSaveHolds).
//   - Otherwise the entry is merged as ApplyFeedbackFixCheck merges it.
//   - When the save stores a new answer for the report's latest entry, the
//     rule of invariant 32 is applied to the report with that answer. A save
//     that keeps an answer already stored applies no rule: the write that
//     stored it, or the entry that made the rule hold, applied it then. A
//     return is dated by the answer write (FeedbackFixReturnTime): the
//     stored time of the answer, or the qualifying entry's stored arrival
//     when that is later, and appends one came_back event at that time
//     with the system as its actor.
func PlanFeedbackFixCheckSave(report FeedbackReport, save FeedbackFixCheckSave, entry FeedbackFixCheckEntry, merged bool, mergeCommit string, at time.Time) FeedbackFixSaveWrite {
	if !FeedbackFixSaveHolds(report, save, merged, mergeCommit) {
		return FeedbackFixSaveWrite{}
	}
	stored, kept := FeedbackFixLookup(report, mergeCommit, at)
	answered := kept && stored.Answer != ""
	check, changed := ApplyFeedbackFixCheck(report.FixCheck, entry, at)
	write := FeedbackFixSaveWrite{Applied: true, Changed: changed, Check: check, Report: report}
	if changed {
		write.Report.FixCheck = &check
	}
	if !answered && entry.Answer != "" && FeedbackReportReturns(write.Report, mergeCommit, at) {
		returnFeedbackReport(&write.Report, FeedbackFixReturnTime(write.Report, entry.At))
		write.Returned = true
		write.Event = FeedbackReportCameBackEventFor(write.Report)
	}
	return write
}

// FeedbackFixReturnTime is the time an answer write dates a return with: the
// answer's stored time, or the stored arrival of the report's latest entry,
// the entry that qualifies the return, when that is later. A worker reads its
// clock before it calls the store, and the lock wait that
// FeedbackFixLockedTime adds does not cover the time before the call, so a
// newer entry with the same stated values can commit in that gap with a
// later arrival. The return then takes that arrival, so it is never dated
// before the entry that caused it, and a reopening by that entry, dated by
// the same arrival, comes before it by the tie rule of invariant 19
// (component-feedback-reports invariants 19 and 32). The stored time of the
// answer itself is unchanged.
func FeedbackFixReturnTime(report FeedbackReport, answeredAt time.Time) time.Time {
	if report.LatestArrivedAt != nil && report.LatestArrivedAt.After(answeredAt) {
		return *report.LatestArrivedAt
	}
	return answeredAt
}

// ApplyFeedbackFixCheck merges one entry into the stored check at the exact
// time now and reports whether it changed. Every backend writes exactly this
// result under the report write lock.
//
//   - A reason no longer kept at now is dropped.
//   - A stored answer for the same stated values, fix task, and merge commit
//     is kept, and the save changes nothing.
//   - Otherwise the entry replaces a kept reason for the same key and is
//     appended as the newest.
//   - Beyond FeedbackFixCheckMaxEntries the oldest entries are dropped: the
//     earliest time first, and at equal times the one stored first.
func ApplyFeedbackFixCheck(stored *FeedbackFixCheck, entry FeedbackFixCheckEntry, now time.Time) (FeedbackFixCheck, bool) {
	kept := []FeedbackFixCheckEntry{}
	changed := false
	if stored != nil {
		for _, existing := range stored.Entries {
			if !FeedbackFixEntryKept(existing, now) {
				changed = true
				continue
			}
			kept = append(kept, existing)
		}
	}
	same := func(existing FeedbackFixCheckEntry) bool {
		return existing.Stated == entry.Stated && existing.FixTaskID == entry.FixTaskID && existing.MergeCommit == entry.MergeCommit
	}
	if index := slices.IndexFunc(kept, same); index >= 0 && kept[index].Answer != "" {
		return FeedbackFixCheck{Entries: kept}, changed
	}
	kept = slices.DeleteFunc(kept, same)
	kept = append(kept, entry)
	for len(kept) > FeedbackFixCheckMaxEntries {
		oldest := 0
		for i := range kept {
			if kept[i].At.Before(kept[oldest].At) {
				oldest = i
			}
		}
		kept = slices.Delete(kept, oldest, oldest+1)
	}
	return FeedbackFixCheck{Entries: kept}, true
}

// checkFeedbackFixCheckEntry reports whether a stored or saved entry is well
// formed, with its times in UTC.
func checkFeedbackFixCheckEntry(entry FeedbackFixCheckEntry) (FeedbackFixCheckEntry, bool) {
	if len(entry.Stated) != 64 || !FeedbackLineInputDigest(entry.Stated) {
		return FeedbackFixCheckEntry{}, false
	}
	if entry.FixTaskID == "" || len(entry.FixTaskID) > feedbackFixTaskIDMax || !FeedbackCommitID(entry.MergeCommit) || entry.At.IsZero() {
		return FeedbackFixCheckEntry{}, false
	}
	switch {
	case entry.Answer != "" && entry.Reason != "":
		return FeedbackFixCheckEntry{}, false
	case entry.Answer == FeedbackFixContains, entry.Answer == FeedbackFixDoesNotContain:
		if entry.RetryAt != nil {
			return FeedbackFixCheckEntry{}, false
		}
	case entry.Answer != "":
		return FeedbackFixCheckEntry{}, false
	case !FeedbackFixStoredReason(entry.Reason):
		return FeedbackFixCheckEntry{}, false
	case entry.RetryAt != nil && !FeedbackFixForgeReason(entry.Reason):
		return FeedbackFixCheckEntry{}, false
	}
	entry.At = entry.At.UTC()
	if entry.RetryAt != nil {
		at := entry.RetryAt.UTC()
		entry.RetryAt = &at
	}
	return entry, true
}

// CheckStoredFeedbackFixCheck keeps only the well-formed entries of a stored
// check, in their order, and at most the newest FeedbackFixCheckMaxEntries
// of them, so a malformed entry proves nothing and the check is asked again.
// Every backend applies it once, where it decodes the stored value.
func CheckStoredFeedbackFixCheck(check FeedbackFixCheck) FeedbackFixCheck {
	out := FeedbackFixCheck{Entries: []FeedbackFixCheckEntry{}}
	for _, entry := range check.Entries {
		if checked, ok := checkFeedbackFixCheckEntry(entry); ok {
			out.Entries = append(out.Entries, checked)
		}
	}
	if extra := len(out.Entries) - FeedbackFixCheckMaxEntries; extra > 0 {
		out.Entries = out.Entries[extra:]
	}
	return out
}

// FeedbackFixCheckJSON renders a check for a durable backend's column, and
// ParseFeedbackFixCheck reads it back. A NULL column, and a value that is not
// one JSON object of entries, is no check.
func FeedbackFixCheckJSON(check FeedbackFixCheck) string {
	if check.Entries == nil {
		check.Entries = []FeedbackFixCheckEntry{}
	}
	return string(core.JSONPayload(check))
}

func ParseFeedbackFixCheck(raw []byte) *FeedbackFixCheck {
	if len(raw) == 0 {
		return nil
	}
	var check FeedbackFixCheck
	if err := json.Unmarshal(raw, &check); err != nil {
		return nil
	}
	checked := CheckStoredFeedbackFixCheck(check)
	return &checked
}

// cloneFeedbackFixCheck copies a check through its stored form, as the
// durable backends' columns do.
func cloneFeedbackFixCheck(check *FeedbackFixCheck) *FeedbackFixCheck {
	if check == nil {
		return nil
	}
	return ParseFeedbackFixCheck([]byte(FeedbackFixCheckJSON(*check)))
}

// ReportFixCheckStore keeps the fix check of reports
// (component-feedback-reports invariants 30 and 31;
// feature-production-feedback-fixes FX-1). Every operation is scoped to the
// context's workspace. Only a save that returns a report to the Inbox
// appends an event (invariant 32; FX-2). It changes no task, work order,
// gate, or next action (invariant 1; DEC-149(1)).
type ReportFixCheckStore interface {
	// ClaimFeedbackFixCheck takes one fix check of a report, under the lock
	// that serializes the writes of the report. It answers the report as
	// stored and whether the claim succeeded. The claim succeeds only when
	// FeedbackFixCheckClaimable holds at the claim's exact time, and then
	// stores FeedbackFixCheckNextAttempt as the time of the next attempt. A
	// refused claim writes nothing. A report the workspace does not hold
	// answers ErrNotFound.
	ClaimFeedbackFixCheck(ctx context.Context, claim FeedbackFixCheckClaim) (FeedbackReport, bool, error)
	// SaveFeedbackFixCheck stores one answer or reason, under the report
	// write lock, as PlanFeedbackFixCheckSave plans it at the save's time. It
	// reads the fix task's latest merge event in the same transaction and
	// writes only when FeedbackFixSaveHolds. When the plan returns the report
	// to the Inbox, the same transaction sets in_inbox and came_back_at and
	// appends the came_back event, and a failed append writes nothing. It
	// answers whether the save applied: false when the report moved on, with
	// nothing written, and true when the save applied, also when a stored
	// answer was kept. A report the workspace does not hold answers
	// ErrNotFound.
	SaveFeedbackFixCheck(ctx context.Context, save FeedbackFixCheckSave) (bool, error)
	// ListDueFeedbackFixChecks returns the reports the query selects in one
	// environment of the workspace that have a fix task and whose fix check
	// is due at the exact time now (FeedbackFixCheckDue) for the commit of the
	// fix task's latest merge event, open and closed, ordered by ID. The
	// selection is bounded before any merge fact is read: by the problem keys
	// a report request named, or to the whole environment only for an
	// accepted watcher signal. A fix task that is not merged, or whose latest
	// merge event holds no full commit ID, makes no report due.
	ListDueFeedbackFixChecks(ctx context.Context, query FeedbackFixCheckDueQuery) ([]FeedbackReport, error)
}

// FeedbackFixCheckDueQuery bounds the due list. EnvironmentID is required.
// Keys selects the reports of those problem keys, at most
// MaxFeedbackReportEntries of them, as one report request names them.
// WholeEnvironment selects every report of the environment instead, which
// only an accepted watcher signal asks for. Exactly one of the two is set.
type FeedbackFixCheckDueQuery struct {
	EnvironmentID    string
	Keys             []string
	WholeEnvironment bool
	Now              time.Time
}

// NormalizeFeedbackFixCheckDueQuery checks a due query before a backend
// reads, and answers the digests of its distinct keys, by which every
// backend keys its reports.
func NormalizeFeedbackFixCheckDueQuery(query FeedbackFixCheckDueQuery) ([]string, error) {
	if query.EnvironmentID == "" || query.Now.IsZero() {
		return nil, fmt.Errorf("a fix check due query needs its environment and time")
	}
	if query.WholeEnvironment == (len(query.Keys) > 0) {
		return nil, fmt.Errorf("a fix check due query names its problem keys or the whole environment")
	}
	if len(query.Keys) > MaxFeedbackReportEntries {
		return nil, fmt.Errorf("a fix check due query names at most %d problem keys", MaxFeedbackReportEntries)
	}
	digests := []string{}
	for _, key := range query.Keys {
		if digest := FeedbackReportKeyDigest(key); !slices.Contains(digests, digest) {
			digests = append(digests, digest)
		}
	}
	return digests, nil
}

// DueFeedbackFixChecks filters candidate reports with the merge facts of
// their fix tasks, read by ID, and orders them by ID. Every backend answers
// ListDueFeedbackFixChecks with it.
func DueFeedbackFixChecks(candidates []FeedbackReport, merged []FeedbackMergedTask, now time.Time) []FeedbackReport {
	commits := map[string]string{}
	for _, task := range merged {
		commits[task.TaskID] = task.MergeCommit
	}
	due := []FeedbackReport{}
	for _, report := range candidates {
		if commit, ok := commits[report.FixTaskID]; ok && FeedbackFixCheckDue(report, commit, now) {
			due = append(due, report)
		}
	}
	slices.SortFunc(due, func(a, b FeedbackReport) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return due
}

// FeedbackFixTaskIDs returns the distinct fix task IDs of reports, in order.
// An empty result reads nothing: a merged-task read with no ID would read
// every merged task of the workspace.
func FeedbackFixTaskIDs(reports []FeedbackReport) []string {
	ids := []string{}
	for _, report := range reports {
		if report.FixTaskID != "" && !slices.Contains(ids, report.FixTaskID) {
			ids = append(ids, report.FixTaskID)
		}
	}
	return ids
}
