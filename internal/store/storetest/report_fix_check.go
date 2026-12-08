package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runFeedbackReportFixCheck holds every backend to the fix check rules of
// component-feedback-reports invariants 30 and 31
// (feature-production-feedback-fixes FX-1): the claim at most once a minute,
// the due list, the guarded save, the limit of ten, the drop of an expired
// reason, the discard by another fix task, the arrival time of the latest
// entry, workspace and environment isolation, and the concurrent pairs. It
// also holds them to the return to the Inbox of invariant 32 (FX-2) on both
// writes that apply it: the entry and the saved answer.
func runFeedbackReportFixCheck(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, Fixture)
	}{
		{"ClaimOncePerMinute", runFixCheckClaim},
		{"ClaimNeedsADueCheck", runFixCheckClaimEligibility},
		{"TwoClaimsAtOnce", runFixCheckConcurrentClaims},
		{"DueList", runFixCheckDueList},
		{"DueListByKeys", runFixCheckDueListByKeys},
		{"SavedAnswerKept", runFixCheckSavedAnswer},
		{"LimitOfTen", runFixCheckLimit},
		{"ExpiredReasonDropped", runFixCheckExpiredReason},
		{"AnotherFixTaskDiscards", runFixCheckAnotherFixTask},
		{"NoStaleSave", runFixCheckStaleSaves},
		{"LatestArrival", runFixCheckLatestArrival},
		{"WorkspaceAndEnvironmentIsolation", runFixCheckIsolation},
		{"SaveAgainstAnEntry", runFixCheckSaveAgainstEntry},
		{"SaveAgainstTheFixTaskAct", runFixCheckSaveAgainstAct},
		{"SaveAgainstTheLinkingWrite", runFixCheckSaveAgainstLinking},
		{"SignatureLeavesTheCheckOut", runFixCheckSignature},
		// The return to the Inbox (invariant 32;
		// feature-production-feedback-fixes FX-2).
		{"ReturnOnAnEntry", runFixReturnOnEntry},
		{"ReturnOnAnAnswer", runFixReturnOnAnswer},
		{"ReturnNeedsAnEntryAfterTheFixTask", runFixReturnArrival},
		{"ReturnOncePerFixTask", runFixReturnOnce},
		{"ReturnNeedsTheLatestEntry", runFixReturnLatestEntry},
		{"ReturnNeedsTheCurrentFixTask", runFixReturnStaleFixTask},
		{"ReturnNeedsAnOpenReport", runFixReturnClosed},
		{"ReturnWithAReopeningEntry", runFixReturnReopeningEntry},
		{"ReturnNotOnAPersonsReopening", runFixReturnPersonReopen},
		{"ReturnAgainForAnotherFixTask", runFixReturnAnotherFixTask},
		{"ReturnWhileTheFixIsNotLive", runFixReturnNotLive},
		{"ReturnEntryAgainstAnswer", runFixReturnEntryAgainstAnswer},
		{"ReturnSameWriteTwice", runFixReturnSameWriteTwice},
		{"ReturnAgainstAPersonsAct", runFixReturnAgainstAct},
		{"ReturnByALateAnswer", runFixReturnLateAnswer},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, factory.fresh(t, nil)) })
	}
}

// fixFixture is one stored report whose fix task is merged.
type fixFixture struct {
	t      *testing.T
	x      Fixture
	env    feedbackEnvironment
	key    string
	report store.FeedbackReport
	task   core.Task
	merge  string
}

var fixCheckSequence int

// newFixFixture stores a report under key that states app and abcdef0, and
// records a merged task as its fix task.
func newFixFixture(t *testing.T, x Fixture, key string) *fixFixture {
	t.Helper()
	fixCheckSequence++
	env := newFeedbackEnvironment(t, x, fmt.Sprintf("Production %s %d", key, fixCheckSequence), "watcher")
	merge := feedbackCommit(fmt.Sprintf("b2%04x", fixCheckSequence))
	task := feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", merge, feedbackTime(-time.Hour)))
	entry := reportEntry(key)
	entry.Repository, entry.Commit = "app", "abcdef0"
	env.sendReports(t, 0, entry)
	f := &fixFixture{t: t, x: x, env: env, key: key, task: task, merge: merge}
	f.setFixTask(task.ID, feedbackTime(time.Second))
	f.report = f.stored()
	return f
}

func (f *fixFixture) stored() store.FeedbackReport {
	f.t.Helper()
	return f.env.reportByKey(f.t, f.key)
}

func (f *fixFixture) setFixTask(taskID string, at time.Time) {
	f.t.Helper()
	report := f.env.reportByKey(f.t, f.key)
	if _, err := f.x.Backend.RecordFeedbackReportAct(actContext(f.x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: taskID, At: at}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixFixture) claimAt(now time.Time) (store.FeedbackReport, bool) {
	f.t.Helper()
	report, claimed, err := f.x.Backend.ClaimFeedbackFixCheck(f.x.Context, store.FeedbackFixCheckClaim{ReportID: f.report.ID, FixTaskID: f.task.ID, MergeCommit: f.merge, Now: now})
	requireOK(f.t, err)
	return report, claimed
}

func (f *fixFixture) saveFor(latest store.FeedbackReportVersion, answer, reason string, retryAt *time.Time, at time.Time) bool {
	f.t.Helper()
	applied, err := f.x.Backend.SaveFeedbackFixCheck(f.x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: latest, FixTaskID: f.task.ID, MergeCommit: f.merge,
		Answer: answer, Reason: reason, RetryAt: retryAt, At: at})
	requireOK(f.t, err)
	return applied
}

func (f *fixFixture) save(answer, reason string, at time.Time) bool {
	f.t.Helper()
	return f.saveFor(f.stored().Latest, answer, reason, nil, at)
}

func (f *fixFixture) due(now time.Time) []string {
	f.t.Helper()
	due, err := f.x.Backend.ListDueFeedbackFixChecks(f.x.Context, store.FeedbackFixCheckDueQuery{EnvironmentID: f.env.id, WholeEnvironment: true, Now: now})
	requireOK(f.t, err)
	ids := make([]string, len(due))
	for i, report := range due {
		ids[i] = report.ID
	}
	return ids
}

func (f *fixFixture) entries() []store.FeedbackFixCheckEntry {
	f.t.Helper()
	report := f.stored()
	if report.FixCheck == nil {
		return nil
	}
	return report.FixCheck.Entries
}

// runFixCheckClaim proves the claim at most once a minute with exact times:
// a claim 1 ns before the stored next attempt is refused, and one at it
// succeeds. A refused claim writes nothing, and a claim changes nothing
// ingest stored.
func runFixCheckClaim(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	if f.report.FixCheckNextAttemptAt != nil || f.report.FixCheck != nil {
		t.Fatalf("a new report=%+v, want no check", f.report)
	}
	first := feedbackTime(time.Minute).Add(789 * time.Nanosecond)
	claimed, ok := f.claimAt(first)
	// The claim decides and records at the moment it holds the report write
	// lock: the caller's time plus the real time it waited, so the next
	// attempt is a minute after a moment no earlier than first, rounded up
	// to the stored microsecond.
	least := store.FeedbackFixCheckNextAttempt(first)
	if !ok || claimed.FixCheckNextAttemptAt == nil || claimed.FixCheckNextAttemptAt.Before(least) || !claimed.FixCheckNextAttemptAt.Before(least.Add(time.Second)) {
		t.Fatalf("first claim=%+v ok=%v, want a next attempt from %v", claimed.FixCheckNextAttemptAt, ok, least)
	}
	next := *claimed.FixCheckNextAttemptAt
	if stored := f.stored(); stored.FixCheckNextAttemptAt == nil || !stored.FixCheckNextAttemptAt.Equal(next) {
		t.Fatalf("stored next attempt=%v, want %v", stored.FixCheckNextAttemptAt, next)
	}
	// A claim a second before the stored next attempt is refused: the real
	// wait for the lock is far shorter than a second.
	if _, ok := f.claimAt(next.Add(-time.Second)); ok {
		t.Fatal("a claim a second before the next attempt succeeded")
	}
	if stored := f.stored(); !stored.FixCheckNextAttemptAt.Equal(next) {
		t.Fatalf("a refused claim wrote %v", stored.FixCheckNextAttemptAt)
	}
	if _, ok := f.claimAt(next); !ok {
		t.Fatal("a claim at the next attempt was refused")
	}
	after := f.stored()
	after.FixCheckNextAttemptAt = nil
	requireReport(t, after, f.report)
	if _, _, err := x.Backend.ClaimFeedbackFixCheck(x.Context, store.FeedbackFixCheckClaim{ReportID: "rpt-000000-000000", FixTaskID: f.task.ID, MergeCommit: f.merge, Now: first}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unknown report err=%v, want not found", err)
	}
}

// runFixCheckClaimEligibility proves that a claim is refused, and writes
// nothing, for another fix task, a blank or malformed merge commit, an entry
// that states no commit and no version, and a kept answer.
func runFixCheckClaimEligibility(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	now := feedbackTime(time.Minute)
	for name, claim := range map[string]store.FeedbackFixCheckClaim{
		"another fix task":     {ReportID: f.report.ID, FixTaskID: "another-task", MergeCommit: f.merge, Now: now},
		"no fix task":          {ReportID: f.report.ID, FixTaskID: "", MergeCommit: f.merge, Now: now},
		"a blank merge commit": {ReportID: f.report.ID, FixTaskID: f.task.ID, MergeCommit: "", Now: now},
		"a short merge commit": {ReportID: f.report.ID, FixTaskID: f.task.ID, MergeCommit: f.merge[:12], Now: now},
	} {
		if _, ok, err := x.Backend.ClaimFeedbackFixCheck(x.Context, claim); err != nil || ok {
			t.Fatalf("%s: claimed=%v err=%v", name, ok, err)
		}
	}
	if stored := f.stored(); stored.FixCheckNextAttemptAt != nil {
		t.Fatalf("a refused claim wrote %v", stored.FixCheckNextAttemptAt)
	}
	// A kept answer leaves nothing to check.
	if !f.save(store.FeedbackFixContains, "", now) {
		t.Fatal("the save did not apply")
	}
	if _, ok := f.claimAt(now.Add(time.Hour)); ok {
		t.Fatal("a claim for an answered entry succeeded")
	}
	// An entry with no commit and no version has no check.
	f.env.sendReports(t, time.Hour, reportEntry(f.key))
	if _, ok := f.claimAt(now.Add(2 * time.Hour)); ok {
		t.Fatal("a claim for an entry with no commit and no version succeeded")
	}
}

// runFixCheckConcurrentClaims proves that claims at once take the check once.
func runFixCheckConcurrentClaims(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	now := feedbackTime(time.Minute)
	results := make([]bool, 6)
	fns := make([]func() error, len(results))
	for i := range fns {
		fns[i] = func() error {
			_, claimed, err := x.Backend.ClaimFeedbackFixCheck(x.Context, store.FeedbackFixCheckClaim{ReportID: f.report.ID, FixTaskID: f.task.ID, MergeCommit: f.merge, Now: now})
			results[i] = claimed
			return err
		}
	}
	for _, err := range runConcurrently(fns...) {
		requireOK(t, err)
	}
	claimed := 0
	for _, ok := range results {
		if ok {
			claimed++
		}
	}
	if claimed != 1 {
		t.Fatalf("%d of %d concurrent claims succeeded, want 1", claimed, len(results))
	}
}

// runFixCheckDueList proves the due list of an environment: a report with a
// merged fix task and a commit is due until its next attempt; a report whose
// fix task is not merged, whose fix task's latest merge event holds no full
// commit ID, whose entry states nothing, that has no fix task, or that is
// answered is never due; a closed report is due like an open one; and the
// list is ordered by ID.
func runFixCheckDueList(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "due")
	now := feedbackTime(time.Minute)
	send := func(key string, stated bool) store.FeedbackReport {
		entry := reportEntry(key)
		if stated {
			entry.Version = "1.2.3"
		}
		f.env.sendReports(t, 0, entry)
		return f.env.reportByKey(t, key)
	}
	setFix := func(report store.FeedbackReport, taskID string) {
		if _, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: taskID, At: feedbackTime(time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	versionOnly := send("version-only", true)
	setFix(versionOnly, f.task.ID)
	unmerged := send("unmerged", true)
	setFix(unmerged, openActTask(t, x).ID)
	noCommit := send("no-merge-commit", true)
	setFix(noCommit, feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", f.merge, feedbackTime(-2*time.Hour)), feedbackMergeEventAt("merge.reconciled", "not-a-commit", feedbackTime(-time.Hour))).ID)
	nothing := send("nothing-stated", false)
	setFix(nothing, f.task.ID)
	send("no-fix-task", true)
	closed := send("closed", true)
	setFix(closed, f.task.ID)
	if _, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: closed.ID, Reason: "done", At: feedbackTime(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	want := []string{f.report.ID, versionOnly.ID, closed.ID}
	sortStrings(want)
	if got := f.due(now); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("due=%v, want %v", got, want)
	}
	// A claim moves the next attempt, and the report is due again at it.
	claimed, _ := f.claimAt(now)
	next := *claimed.FixCheckNextAttemptAt
	without := []string{versionOnly.ID, closed.ID}
	sortStrings(without)
	if got := f.due(next.Add(-time.Nanosecond)); fmt.Sprint(got) != fmt.Sprint(without) {
		t.Fatalf("due 1 ns before the next attempt=%v, want %v", got, without)
	}
	if got := f.due(next); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("due at the next attempt=%v, want %v", got, want)
	}
	// An answer ends the check for good.
	f.save(store.FeedbackFixDoesNotContain, "", now)
	if got := f.due(next.Add(48 * time.Hour)); fmt.Sprint(got) != fmt.Sprint(without) {
		t.Fatalf("due after an answer=%v, want %v", got, without)
	}
}

func sortStrings(values []string) {
	for i := range values {
		for j := i + 1; j < len(values); j++ {
			if values[j] < values[i] {
				values[i], values[j] = values[j], values[i]
			}
		}
	}
}

// runFixCheckSavedAnswer proves that a saved answer is stored with the
// stated values' digest, the fix task, the merge commit, and the attempt's
// time cut to the stored precision, that it is used, and that a second save
// for the same key keeps the stored answer.
func runFixCheckSavedAnswer(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	at := feedbackTime(time.Minute).Add(789 * time.Nanosecond)
	if !f.save(store.FeedbackFixContains, "", at) {
		t.Fatal("the save did not apply")
	}
	entries := f.entries()
	// The save records the moment it holds the report write lock, cut to
	// the stored microsecond: no earlier than the attempt's time.
	want := store.FeedbackFixCheckEntry{Stated: store.FeedbackFixStatedDigest(f.report.Latest), FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains}
	if len(entries) == 1 {
		want.At = entries[0].At
	}
	if len(entries) != 1 || fmt.Sprint(entries[0]) != fmt.Sprint(want) || entries[0].At.Before(store.EnvironmentTime(at)) || !entries[0].At.Before(at.Add(time.Second)) || !entries[0].At.Equal(store.EnvironmentTime(entries[0].At)) {
		t.Fatalf("stored entries=%+v, want %+v at a time from %v", entries, want, store.EnvironmentTime(at))
	}
	savedAt := entries[0].At
	if entry, kept := store.FeedbackFixLookup(f.stored(), f.merge, at.Add(1000*time.Hour)); !kept || entry.Answer != store.FeedbackFixContains {
		t.Fatalf("lookup=%+v kept=%v", entry, kept)
	}
	// A later save for the same key, a reason included, keeps the answer.
	if !f.save("", "forge_status", at.Add(time.Minute)) {
		t.Fatal("the second save did not apply")
	}
	if entries := f.entries(); len(entries) != 1 || entries[0].Answer != store.FeedbackFixContains || !entries[0].At.Equal(savedAt) {
		t.Fatalf("after a second save=%+v", entries)
	}
	// A reason with a retry time is stored with it.
	f.env.sendReports(t, time.Hour, func() store.FeedbackReportEntry {
		entry := reportEntry(f.key)
		entry.Commit = "abcdef1"
		return entry
	}())
	retry := at.Add(30 * time.Minute)
	if !f.saveFor(f.stored().Latest, "", "forge_rate_limited", &retry, at.Add(2*time.Hour)) {
		t.Fatal("the reason save did not apply")
	}
	if entries := f.entries(); len(entries) != 2 || entries[1].Reason != "forge_rate_limited" || entries[1].RetryAt == nil || !entries[1].RetryAt.Equal(store.EnvironmentTime(retry).Add(time.Microsecond)) || entries[1].RetryAt.Before(retry) {
		t.Fatalf("after a reason=%+v", entries)
	}
}

// runFixCheckLimit proves the limit of ten answers and reasons: an eleventh
// stated commit drops the oldest.
func runFixCheckLimit(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	commits := []string{}
	for i := range store.FeedbackFixCheckMaxEntries + 1 {
		entry := reportEntry(f.key)
		entry.Repository, entry.Commit = "app", fmt.Sprintf("%07x", 0xa00000+i)
		f.env.sendReports(t, time.Duration(i+1)*time.Minute, entry)
		commits = append(commits, entry.Commit)
		if !f.save(store.FeedbackFixDoesNotContain, "", feedbackTime(time.Duration(i+1)*time.Minute)) {
			t.Fatalf("save %d did not apply", i)
		}
	}
	entries := f.entries()
	if len(entries) != store.FeedbackFixCheckMaxEntries {
		t.Fatalf("stored %d entries, want %d", len(entries), store.FeedbackFixCheckMaxEntries)
	}
	if entries[0].Stated != store.FeedbackFixStatedDigest(store.FeedbackReportVersion{Repository: "app", Commit: commits[1]}) ||
		entries[len(entries)-1].Stated != store.FeedbackFixStatedDigest(store.FeedbackReportVersion{Repository: "app", Commit: commits[len(commits)-1]}) {
		t.Fatalf("stored entries=%+v, want the newest ten", entries)
	}
}

// runFixCheckExpiredReason proves that a forge failure reason is kept for ten
// minutes, so the report is not due before then, and that the next save
// drops it once it expired.
func runFixCheckExpiredReason(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	at := feedbackTime(time.Minute)
	f.claimAt(at)
	if !f.save("", "forge_status", at) {
		t.Fatal("the save did not apply")
	}
	// The reason is kept from the time the save recorded, the moment it
	// held the report write lock.
	until := f.entries()[0].At.Add(store.FeedbackFixForgeReasonKeep)
	if got := f.due(until.Add(-time.Nanosecond)); len(got) != 0 {
		t.Fatalf("due while the reason is kept=%v", got)
	}
	if got := f.due(until); len(got) != 1 || got[0] != f.report.ID {
		t.Fatalf("due once the reason expired=%v", got)
	}
	// Another stated commit is saved at the drop time: the expired reason is
	// dropped and only the new entry stays.
	entry := reportEntry(f.key)
	entry.Repository, entry.Commit = "app", "abcdef9"
	f.env.sendReports(t, time.Hour, entry)
	if !f.save(store.FeedbackFixDoesNotContain, "", until) {
		t.Fatal("the save did not apply")
	}
	if entries := f.entries(); len(entries) != 1 || entries[0].Answer != store.FeedbackFixDoesNotContain {
		t.Fatalf("entries after the drop=%+v", entries)
	}
}

// runFixCheckAnotherFixTask proves that recording another fix task discards
// the answers and reasons and keeps the time of the next attempt, and that
// recording the same fix task again discards nothing.
func runFixCheckAnotherFixTask(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	at := feedbackTime(time.Minute)
	claimed, _ := f.claimAt(at)
	f.save(store.FeedbackFixContains, "", at)
	f.setFixTask(f.task.ID, at.Add(time.Second))
	if entries := f.entries(); len(entries) != 1 {
		t.Fatalf("the same fix task discarded the answers: %+v", entries)
	}
	other := feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", feedbackCommit("c3"), feedbackTime(-time.Hour)))
	f.setFixTask(other.ID, at.Add(2*time.Second))
	stored := f.stored()
	if stored.FixTaskID != other.ID || stored.FixCheck != nil || stored.CameBackAt != nil {
		t.Fatalf("after another fix task=%+v", stored)
	}
	if stored.FixCheckNextAttemptAt == nil || !stored.FixCheckNextAttemptAt.Equal(*claimed.FixCheckNextAttemptAt) {
		t.Fatalf("the act moved the next attempt to %v", stored.FixCheckNextAttemptAt)
	}
}

// runFixCheckStaleSaves proves that a save writes nothing and reports it
// after a newer entry, after another fix task, and after a changed merge
// commit.
func runFixCheckStaleSaves(t *testing.T, x Fixture) {
	at := feedbackTime(time.Minute)
	t.Run("a newer entry", func(t *testing.T) {
		f := newFixFixture(t, x, "newer")
		began := f.stored().Latest
		entry := reportEntry(f.key)
		entry.Repository, entry.Commit = "app", "abcdef1"
		f.env.sendReports(t, time.Hour, entry)
		if f.saveFor(began, store.FeedbackFixContains, "", nil, at) {
			t.Fatal("a save after a newer entry applied")
		}
		if entries := f.entries(); len(entries) != 0 {
			t.Fatalf("a refused save wrote %+v", entries)
		}
	})
	t.Run("an entry that states the same values", func(t *testing.T) {
		f := newFixFixture(t, x, "same")
		began := f.stored().Latest
		entry := reportEntry(f.key)
		entry.Repository, entry.Commit = "app", "abcdef0"
		f.env.sendReports(t, time.Hour, entry)
		if !f.saveFor(began, store.FeedbackFixContains, "", nil, at) {
			t.Fatal("a save for the same stated values did not apply")
		}
	})
	t.Run("another fix task", func(t *testing.T) {
		f := newFixFixture(t, x, "other-task")
		f.setFixTask(feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", f.merge, feedbackTime(-time.Hour))).ID, at)
		if f.save(store.FeedbackFixContains, "", at) {
			t.Fatal("a save after another fix task applied")
		}
		if entries := f.entries(); len(entries) != 0 {
			t.Fatalf("a refused save wrote %+v", entries)
		}
	})
	t.Run("a changed merge commit", func(t *testing.T) {
		f := newFixFixture(t, x, "merge")
		requireOK(t, x.Backend.AppendEvent(x.Context, func() core.Event {
			event := feedbackMergeEventAt("merge.reconciled", feedbackCommit("d4"), feedbackTime(-time.Minute))
			event.TaskID = f.task.ID
			return event
		}()))
		if f.save(store.FeedbackFixContains, "", at) {
			t.Fatal("a save after a changed merge commit applied")
		}
		if entries := f.entries(); len(entries) != 0 {
			t.Fatalf("a refused save wrote %+v", entries)
		}
	})
	t.Run("a merge event without a commit", func(t *testing.T) {
		f := newFixFixture(t, x, "no-commit")
		requireOK(t, x.Backend.AppendEvent(x.Context, func() core.Event {
			event := feedbackMergeEventAt("merge.reconciled", "", feedbackTime(-time.Minute))
			event.TaskID = f.task.ID
			return event
		}()))
		if f.save(store.FeedbackFixContains, "", at) {
			t.Fatal("a save after a merge event without a commit applied")
		}
	})
	t.Run("an unknown report", func(t *testing.T) {
		if _, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: "rpt-000000-000000", Latest: store.FeedbackReportVersion{Commit: "abcdef0"}, FixTaskID: "t", MergeCommit: feedbackCommit("b2"), Answer: store.FeedbackFixContains, At: at}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("err=%v, want not found", err)
		}
	})
}

// runFixCheckLatestArrival proves that every entry stores its request's
// arrival as the time the latest entry arrived (component-feedback-reports
// invariant 4; FX-1), also one that states no commit and no version and one
// with an older last-seen time. A write that is stored after a fix task is
// recorded, for a request that arrived before it, keeps the earlier arrival,
// so the entry does not count as reported after the fix task (invariant 32).
func runFixCheckLatestArrival(t *testing.T, x Fixture) {
	requireArrival := func(name string, report store.FeedbackReport, arrived time.Time) {
		t.Helper()
		if report.LatestArrivedAt == nil || !report.LatestArrivedAt.Equal(store.EnvironmentTime(arrived)) {
			t.Fatalf("%s: latest arrival=%v, want the request's arrival %v", name, report.LatestArrivedAt, store.EnvironmentTime(arrived))
		}
	}
	env := newFeedbackEnvironment(t, x, "Production arrivals", "watcher")
	env.sendReports(t, 0, reportEntry("crash"))
	requireArrival("a new report", env.reportByKey(t, "crash"), feedbackTime(0))
	older := reportEntry("crash")
	older.FirstSeen, older.LastSeen = feedbackReportTimePtr(-2*time.Hour), feedbackReportTimePtr(-time.Hour)
	env.sendReports(t, time.Minute, older)
	report := env.reportByKey(t, "crash")
	requireArrival("a later entry with an older last-seen time", report, feedbackTime(time.Minute))
	if !report.LastSeen.Equal(store.EnvironmentTime(feedbackTime(0))) {
		t.Fatalf("last_seen=%v moved back", report.LastSeen)
	}

	// A request arrives at 2:00, a person records a fix task at 2:10, and
	// the request's write is stored after the act.
	f := newFixFixture(t, x, "delayed")
	arrived := feedbackTime(2 * time.Minute)
	recorded := arrived.Add(10 * time.Second)
	other := feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", feedbackCommit("b3"), feedbackTime(-time.Hour)))
	f.setFixTask(other.ID, recorded)
	entry := reportEntry("delayed")
	entry.Repository, entry.Commit = "app", "abcdef0"
	requireOK(t, ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(2*time.Minute, entry))))
	report = f.stored()
	requireArrival("a write stored after the fix task", report, arrived)
	if report.FixTaskID != other.ID || report.FixTaskSetAt == nil || !report.FixTaskSetAt.Equal(store.EnvironmentTime(recorded)) || !report.LatestArrivedAt.Before(*report.FixTaskSetAt) {
		t.Fatalf("latest arrival=%v, fix task recorded at %v: the entry counts as reported after the fix task", report.LatestArrivedAt, report.FixTaskSetAt)
	}
}

// runFixCheckIsolation proves that the claim, the save, and the due list
// keep their workspace and their environment.
func runFixCheckIsolation(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "crash")
	now := feedbackTime(time.Minute)
	other := newFeedbackEnvironment(t, x, "Staging isolation", "watcher")
	if due, err := x.Backend.ListDueFeedbackFixChecks(x.Context, store.FeedbackFixCheckDueQuery{EnvironmentID: other.id, WholeEnvironment: true, Now: now}); err != nil || len(due) != 0 {
		t.Fatalf("another environment's due list=%+v err=%v", due, err)
	}
	foreign := foreignContext(t, x)
	if due, err := x.Backend.ListDueFeedbackFixChecks(foreign, store.FeedbackFixCheckDueQuery{EnvironmentID: f.env.id, WholeEnvironment: true, Now: now}); err != nil || len(due) != 0 {
		t.Fatalf("another workspace's due list=%+v err=%v", due, err)
	}
	if _, _, err := x.Backend.ClaimFeedbackFixCheck(foreign, store.FeedbackFixCheckClaim{ReportID: f.report.ID, FixTaskID: f.task.ID, MergeCommit: f.merge, Now: now}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a claim from another workspace err=%v, want not found", err)
	}
	if _, err := x.Backend.SaveFeedbackFixCheck(foreign, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.report.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains, At: now}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a save from another workspace err=%v, want not found", err)
	}
	if stored := f.stored(); stored.FixCheckNextAttemptAt != nil || stored.FixCheck != nil {
		t.Fatalf("another workspace wrote %+v", stored)
	}
	if got := f.due(now); len(got) != 1 || got[0] != f.report.ID {
		t.Fatalf("due=%v", got)
	}
}

// runFixCheckSaveAgainstEntry runs a save and a newer entry at once: both are
// serialized under the report write lock, the entry's count is never lost,
// and a saved answer never answers for the newer entry.
func runFixCheckSaveAgainstEntry(t *testing.T, x Fixture) {
	for round := range 3 {
		f := newFixFixture(t, x, fmt.Sprintf("entry-%d", round))
		began := f.stored()
		entry := reportEntry(f.key)
		entry.Repository, entry.Commit = "app", "abcdef1"
		var applied bool
		errs := runConcurrently(
			func() error {
				var err error
				applied, err = x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: began.ID, Latest: began.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains, At: feedbackTime(time.Minute)})
				return err
			},
			func() error {
				return ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour, entry)))
			},
		)
		for _, err := range errs {
			requireOK(t, err)
		}
		after := f.stored()
		if after.Count != began.Count+1 || after.Latest.Commit != "abcdef1" {
			t.Fatalf("round %d: the entry was lost: %+v", round, after)
		}
		if _, kept := store.FeedbackFixLookup(after, f.merge, feedbackTime(2*time.Hour)); kept {
			t.Fatalf("round %d: the answer for the older entry answers the newer one", round)
		}
		entries := []store.FeedbackFixCheckEntry{}
		if after.FixCheck != nil {
			entries = after.FixCheck.Entries
		}
		if applied != (len(entries) == 1) || (applied && entries[0].Stated != store.FeedbackFixStatedDigest(began.Latest)) {
			t.Fatalf("round %d: applied=%v entries=%+v", round, applied, entries)
		}
	}
}

// runFixCheckSaveAgainstAct runs a save and the recording of another fix
// task at once: whichever runs first, no answer for the earlier fix task
// stays stored.
func runFixCheckSaveAgainstAct(t *testing.T, x Fixture) {
	for round := range 3 {
		f := newFixFixture(t, x, fmt.Sprintf("act-%d", round))
		other := feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", f.merge, feedbackTime(-time.Hour)))
		errs := runConcurrently(
			func() error {
				_, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.report.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains, At: feedbackTime(time.Minute)})
				return err
			},
			func() error {
				_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: f.report.ID, TaskID: other.ID, At: feedbackTime(time.Minute)})
				return err
			},
		)
		for _, err := range errs {
			requireOK(t, err)
		}
		after := f.stored()
		if after.FixTaskID != other.ID || (after.FixCheck != nil && len(after.FixCheck.Entries) != 0) {
			t.Fatalf("round %d: after the save and the act=%+v %+v", round, after.FixTaskID, after.FixCheck)
		}
	}
}

// runFixCheckSaveAgainstLinking runs a save and the linking work's write of
// its stored progress at once: both are kept.
func runFixCheckSaveAgainstLinking(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "linking")
	attempt := feedbackTime(time.Minute)
	if _, claimed, err := x.Backend.ClaimFeedbackReportLinking(x.Context, f.report.ID, attempt); err != nil || !claimed {
		t.Fatalf("linking claim=%v err=%v", claimed, err)
	}
	step := store.FeedbackLineStep{Repository: "app", Slug: "acme/app", Commit: feedbackCommit("ab")}
	errs := runConcurrently(
		func() error {
			_, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.report.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixDoesNotContain, At: attempt})
			return err
		},
		func() error {
			_, err := x.Backend.SaveFeedbackLineProgress(x.Context, f.report.ID, attempt, step)
			return err
		},
	)
	for _, err := range errs {
		requireOK(t, err)
	}
	after := f.stored()
	if after.LineProgress == nil || after.LineProgress.Commit != step.Commit || after.FixCheck == nil || len(after.FixCheck.Entries) != 1 {
		t.Fatalf("after both writes: progress=%+v check=%+v", after.LineProgress, after.FixCheck)
	}
}

// runFixCheckSignature proves that the claim and the save change no activity
// validation signature: the columns only the check writes are left out.
func runFixCheckSignature(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "signature")
	at := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	read := func() store.ActivityValidation {
		validation, err := x.Backend.ReadActivityValidation(x.Context, at)
		requireOK(t, err)
		return validation
	}
	before := read()
	f.claimAt(feedbackTime(time.Minute))
	f.save("", "forge_status", feedbackTime(time.Minute))
	f.save(store.FeedbackFixDoesNotContain, "", feedbackTime(2*time.Minute))
	if after := read(); after.Signature != before.Signature {
		t.Fatal("the fix check changed the activity signature")
	}
	// A later entry, which moves the arrival time of the latest entry,
	// changes it.
	f.env.sendReports(t, time.Hour, reportEntry(f.key))
	if after := read(); after.Signature == before.Signature {
		t.Fatal("a later entry left the activity signature unchanged")
	}
}

// runFixCheckDueListByKeys proves that a keyed due query, the one a report
// request makes, selects only the reports of its keys in its environment,
// before any merge fact is read, and that a query must name its keys or the
// whole environment.
func runFixCheckDueListByKeys(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "named")
	now := feedbackTime(time.Minute)
	other := reportEntry("unnamed")
	other.Repository, other.Commit = "app", "abcdef0"
	f.env.sendReports(t, 0, other)
	unnamed := f.env.reportByKey(t, "unnamed")
	if _, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: unnamed.ID, TaskID: f.task.ID, At: feedbackTime(time.Second)}); err != nil {
		t.Fatal(err)
	}
	// The same key in another environment is not selected.
	elsewhere := newFeedbackEnvironment(t, x, "Elsewhere keyed", "watcher")
	named := reportEntry("named")
	named.Repository, named.Commit = "app", "abcdef0"
	elsewhere.sendReports(t, 0, named)
	if _, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: elsewhere.reportByKey(t, "named").ID, TaskID: f.task.ID, At: feedbackTime(time.Second)}); err != nil {
		t.Fatal(err)
	}
	ids := func(query store.FeedbackFixCheckDueQuery) []string {
		t.Helper()
		due, err := x.Backend.ListDueFeedbackFixChecks(x.Context, query)
		requireOK(t, err)
		out := []string{}
		for _, report := range due {
			out = append(out, report.ID)
		}
		return out
	}
	if got := ids(store.FeedbackFixCheckDueQuery{EnvironmentID: f.env.id, Keys: []string{"named", "no-such-key", "named"}, Now: now}); fmt.Sprint(got) != fmt.Sprint([]string{f.report.ID}) {
		t.Fatalf("keyed due list=%v, want only %s", got, f.report.ID)
	}
	want := []string{f.report.ID, unnamed.ID}
	sortStrings(want)
	if got := ids(store.FeedbackFixCheckDueQuery{EnvironmentID: f.env.id, WholeEnvironment: true, Now: now}); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("whole environment due list=%v, want %v", got, want)
	}
	for name, query := range map[string]store.FeedbackFixCheckDueQuery{
		"neither keys nor the environment": {EnvironmentID: f.env.id, Now: now},
		"both keys and the environment":    {EnvironmentID: f.env.id, Keys: []string{"named"}, WholeEnvironment: true, Now: now},
		"no environment":                   {Keys: []string{"named"}, Now: now},
	} {
		if _, err := x.Backend.ListDueFeedbackFixChecks(x.Context, query); err == nil {
			t.Fatalf("%s: the query was accepted", name)
		}
	}
}

// fixStated is an entry under the fixture's key that states app and commit.
func (f *fixFixture) fixStated(commit string) store.FeedbackReportEntry {
	entry := reportEntry(f.key)
	entry.Repository, entry.Commit = "app", commit
	return entry
}

// sendStated sends an entry that states app and commit, arriving at offset.
func (f *fixFixture) sendStated(arrival time.Duration, commit string) {
	f.t.Helper()
	f.env.sendReports(f.t, arrival, f.fixStated(commit))
}

// act records a person's act on the fixture's report.
func (f *fixFixture) act(act store.FeedbackReportAct) {
	f.t.Helper()
	act.ReportID = f.report.ID
	if _, err := f.x.Backend.RecordFeedbackReportAct(actContext(f.x), act); err != nil {
		f.t.Fatal(err)
	}
}

// replaceFixTask records another merged fix task, with the fixture's merge
// commit unless commit is set, and makes it the fixture's fix task.
func (f *fixFixture) replaceFixTask(at time.Time, commit string) {
	f.t.Helper()
	if commit == "" {
		commit = f.merge
	}
	task := feedbackMergedTask(f.t, f.x, "app", "", feedbackMergeEventAt("merge.confirmed", commit, feedbackTime(-time.Hour)))
	f.setFixTask(task.ID, at)
	f.task, f.merge = task, commit
}

// cameBackEvents returns the workspace's came_back events in the order the
// fixture reads them: by event time, then ID.
func cameBackEvents(t *testing.T, x Fixture) []core.Event {
	t.Helper()
	out := []core.Event{}
	for _, event := range reportEvents(t, x) {
		if event.Kind == store.FeedbackReportCameBackEvent {
			out = append(out, event)
		}
	}
	return out
}

// reportCameBackEvents returns the came_back events of one report.
func reportCameBackEvents(t *testing.T, x Fixture, reportID string) []core.Event {
	t.Helper()
	out := []core.Event{}
	for _, event := range cameBackEvents(t, x) {
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if payload["report_id"] == reportID {
			out = append(out, event)
		}
	}
	return out
}

// requireCameBack checks a returned report and its one event: the report is
// in the Inbox with came_back_at at the time of the return, and the event
// is task-less, by the system, at that time, with exactly the report's ID,
// the environment's ID, and the fix task's ID, and no text of the report.
func requireCameBack(t *testing.T, report store.FeedbackReport, event core.Event, fixTaskID string, at time.Time) {
	t.Helper()
	if !report.InInbox || report.CameBackAt == nil || !report.CameBackAt.Equal(at) {
		t.Fatalf("returned report in_inbox=%v came_back_at=%v, want true at %v", report.InInbox, report.CameBackAt, at)
	}
	if event.Kind != store.FeedbackReportCameBackEvent || event.TaskID != "" || event.ActorID != store.SystemActor().ID || event.ActorRole != core.ActorSystem || !event.At.Equal(at) {
		t.Fatalf("came_back event=%+v, want a task-less event by the system at %v", event, at)
	}
	var payload map[string]any
	requireOK(t, json.Unmarshal(event.Payload, &payload))
	want := map[string]any{"report_id": report.ID, "environment_id": report.EnvironmentID, "task_id": fixTaskID}
	if fmt.Sprint(payload) != fmt.Sprint(want) {
		t.Fatalf("came_back payload=%v, want exactly %v", payload, want)
	}
	for _, text := range []string{report.Key, report.Summary} {
		if strings.Contains(string(event.Payload), text) {
			t.Fatalf("came_back payload %s holds report text %q", event.Payload, text)
		}
	}
}

// requireNoReturn checks that the report holds no return and that the
// workspace holds want came_back events.
func requireNoReturn(t *testing.T, x Fixture, report store.FeedbackReport, want int, what string) {
	t.Helper()
	if report.CameBackAt != nil {
		t.Fatalf("%s: came_back_at=%v, want none", what, report.CameBackAt)
	}
	if got := len(cameBackEvents(t, x)); got != want {
		t.Fatalf("%s: %d came_back events, want %d", what, got, want)
	}
}

// runFixReturnOnEntry proves the return on the entry path: an answer that
// the commit contains the fix is stored before the entry, for an entry that
// arrived before the fix task was recorded, so the save returns nothing. A
// later entry that states the same values arrives after the recording and
// returns the open report in its own transaction, dated by its arrival, with
// one event and one workspace notice. It changes nothing else an entry does
// not change.
func runFixReturnOnEntry(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "entry")
	if !f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute)) {
		t.Fatal("the save did not apply")
	}
	before := f.stored()
	if before.InInbox {
		t.Fatal("the report is in the Inbox after the fix-task act")
	}
	requireNoReturn(t, x, before, 0, "an answer for an entry that arrived before the fix task")
	notices := x.Backend.Changes().Subscribe(x.Workspace, changes.Workspace)
	defer notices.Close()
	settle(notices)
	f.sendStated(time.Hour, "abcdef0")
	if n := awaitNotice(t, notices, "workspace notice after a return"); n.Kind != changes.Workspace || n.Workspace != x.Workspace {
		t.Fatalf("notice=%+v", n)
	}
	after := f.stored()
	events := cameBackEvents(t, x)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one", events)
	}
	requireCameBack(t, after, events[0], f.task.ID, store.EnvironmentTime(feedbackTime(time.Hour)))
	// Only what an entry changes and what the return owns differ.
	want := before
	want.Count, want.LastSeen, want.LatestArrivedAt = before.Count+1, store.EnvironmentTime(feedbackTime(time.Hour)), after.LatestArrivedAt
	want.InInbox, want.CameBackAt = true, after.CameBackAt
	requireReport(t, after, want)
	if after.State != store.FeedbackReportOpen || after.ReopenedAt != nil || after.FixTaskID != f.task.ID {
		t.Fatalf("the return changed the state, a reopening, or the fix task: %+v", after)
	}
}

// runFixReturnOnAnswer proves the return on the answer path: an entry that
// arrived after the fix task was recorded has no answer yet, so it returns
// nothing; the save of the answer that its commit contains the fix returns
// the report in the save's transaction, dated by the save, with one event
// and one notice.
func runFixReturnOnAnswer(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "answer")
	f.sendStated(time.Hour, "abcdef0")
	requireNoReturn(t, x, f.stored(), 0, "an entry without an answer")
	notices := x.Backend.Changes().Subscribe(x.Workspace, changes.Workspace)
	defer notices.Close()
	settle(notices)
	if !f.save(store.FeedbackFixContains, "", feedbackTime(2*time.Hour)) {
		t.Fatal("the save did not apply")
	}
	if n := awaitNotice(t, notices, "workspace notice after a return"); n.Kind != changes.Workspace || n.Workspace != x.Workspace {
		t.Fatalf("notice=%+v", n)
	}
	after := f.stored()
	entries := f.entries()
	events := cameBackEvents(t, x)
	if len(entries) != 1 || len(events) != 1 {
		t.Fatalf("entries=%+v events=%+v, want one each", entries, events)
	}
	// The return is dated by the save: the stored time of the answer.
	requireCameBack(t, after, events[0], f.task.ID, entries[0].At)
	if entries[0].At.Before(store.EnvironmentTime(feedbackTime(2 * time.Hour))) {
		t.Fatalf("the save stored %v, before its time", entries[0].At)
	}
	// An answer that the commit does not contain the fix returns nothing.
	g := newFixFixture(t, x, "quiet")
	g.sendStated(time.Hour, "abcdef0")
	g.save(store.FeedbackFixDoesNotContain, "", feedbackTime(2*time.Hour))
	requireNoReturn(t, x, g.stored(), 1, "an answer that the commit does not contain the fix")
	// A reason returns nothing.
	h := newFixFixture(t, x, "reason")
	h.sendStated(time.Hour, "abcdef0")
	h.save("", "forge_status", feedbackTime(2*time.Hour))
	requireNoReturn(t, x, h.stored(), 1, "a reason")
}

// runFixReturnArrival proves that the entry must arrive after the fix task
// was recorded: an entry that arrived before it, and one that arrived at the
// same stored time, return nothing, on both writes; the next entry, one
// microsecond later, returns the report.
func runFixReturnArrival(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "arrival")
	recorded := feedbackTime(time.Hour)
	f.replaceFixTask(recorded, "")
	// Arrived before the recording: neither write returns.
	requireOK(t, ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour-time.Microsecond, f.fixStated("abcdef0")))))
	f.save(store.FeedbackFixContains, "", feedbackTime(2*time.Hour))
	requireNoReturn(t, x, f.stored(), 0, "an entry that arrived before the fix task")
	// Arrived at the recording: a tie is not after.
	f.sendStated(time.Hour, "abcdef0")
	report := f.stored()
	if !report.LatestArrivedAt.Equal(*report.FixTaskSetAt) {
		t.Fatalf("latest arrival=%v, fix task recorded at %v: want a tie", report.LatestArrivedAt, report.FixTaskSetAt)
	}
	requireNoReturn(t, x, report, 0, "an entry that arrived at the recording")
	// Arrived one microsecond after: the stored answer returns the report.
	f.sendStated(time.Hour+time.Microsecond, "abcdef0")
	events := cameBackEvents(t, x)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one", events)
	}
	requireCameBack(t, f.stored(), events[0], f.task.ID, store.EnvironmentTime(feedbackTime(time.Hour+time.Microsecond)))

	// The answer path decides the same way: a save for a tied entry returns
	// nothing.
	g := newFixFixture(t, x, "tied-answer")
	g.replaceFixTask(recorded, "")
	g.sendStated(time.Hour, "abcdef0")
	g.save(store.FeedbackFixContains, "", feedbackTime(2*time.Hour))
	requireNoReturn(t, x, g.stored(), 1, "an answer for an entry that arrived at the recording")
}

// runFixReturnOnce proves one return for each fix task: a second containing
// entry and a second save record nothing while the report holds
// came_back_at: no event, no notice, and no change of in_inbox, also after a
// person's act took the report out of the Inbox.
func runFixReturnOnce(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "once")
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.sendStated(time.Hour, "abcdef0")
	returned := f.stored()
	if returned.CameBackAt == nil || len(cameBackEvents(t, x)) != 1 {
		t.Fatalf("first return=%+v", returned)
	}
	notices := x.Backend.Changes().Subscribe(x.Workspace, changes.Workspace)
	defer notices.Close()
	settle(notices)
	// A second containing entry while the report is in the Inbox.
	f.sendStated(2*time.Hour, "abcdef0")
	expectQuiet(t, notices, "a second containing entry")
	if after := f.stored(); !after.InInbox || after.CameBackAt == nil || !after.CameBackAt.Equal(*returned.CameBackAt) || len(cameBackEvents(t, x)) != 1 {
		t.Fatalf("a second containing entry recorded a return: %+v", after)
	}
	// A person's act takes the report out of the Inbox, as it does today.
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActLink, TaskID: mergedActTask(t, x, "").ID, At: feedbackTime(3 * time.Hour)})
	if after := f.stored(); after.InInbox || after.CameBackAt == nil {
		t.Fatalf("after a person's act=%+v, want out of the Inbox with came_back_at kept", after)
	}
	settle(notices)
	// Later entries and saves for the same fix task do not set it again.
	f.sendStated(4*time.Hour, "abcdef0")
	f.save(store.FeedbackFixContains, "", feedbackTime(5*time.Hour))
	f.sendStated(6*time.Hour, "abcdef1")
	f.save(store.FeedbackFixContains, "", feedbackTime(7*time.Hour))
	expectQuiet(t, notices, "containing entries and answers after a return")
	if after := f.stored(); after.InInbox || after.CameBackAt == nil || !after.CameBackAt.Equal(*returned.CameBackAt) || len(cameBackEvents(t, x)) != 1 {
		t.Fatalf("a later entry or answer for the same fix task recorded a return: %+v", after)
	}
}

// runFixReturnLatestEntry proves that only the answer for the latest entry
// counts: a kept answer for older stated values stays cached and returns
// nothing for a newer entry, a save for stated values that are no longer the
// latest writes nothing, and an entry that states the answered values again
// returns the report.
func runFixReturnLatestEntry(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "latest")
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	older := f.stored().Latest
	// A newer entry states other values after the recording.
	f.sendStated(time.Hour, "abcdef1")
	requireNoReturn(t, x, f.stored(), 0, "a newer entry with no answer of its own")
	if entries := f.entries(); len(entries) != 1 || entries[0].Stated != store.FeedbackFixStatedDigest(older) {
		t.Fatalf("the answer for the older values is not kept: %+v", entries)
	}
	// A save for the older values writes nothing.
	if f.saveFor(older, store.FeedbackFixContains, "", nil, feedbackTime(2*time.Hour)) {
		t.Fatal("a save for older stated values applied")
	}
	requireNoReturn(t, x, f.stored(), 0, "a save for older stated values")
	// The older values stated again: the kept answer returns the report.
	f.sendStated(3*time.Hour, "abcdef0")
	events := cameBackEvents(t, x)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one", events)
	}
	requireCameBack(t, f.stored(), events[0], f.task.ID, store.EnvironmentTime(feedbackTime(3*time.Hour)))
}

// runFixReturnStaleFixTask proves that an answer for a fix task that was
// replaced, or for another merge commit, returns nothing, and that a kept
// answer of the earlier fix task never returns the report for the new one.
func runFixReturnStaleFixTask(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "stale")
	staleTask, staleMerge := f.task, f.merge
	f.sendStated(time.Hour, "abcdef0")
	f.replaceFixTask(feedbackTime(2*time.Hour), feedbackCommit("c4"))
	applied, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.stored().Latest, FixTaskID: staleTask.ID, MergeCommit: staleMerge,
		Answer: store.FeedbackFixContains, At: feedbackTime(3 * time.Hour)})
	requireOK(t, err)
	if applied {
		t.Fatal("a save for the replaced fix task applied")
	}
	// A save for the current fix task but the earlier merge commit.
	applied, err = x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.stored().Latest, FixTaskID: f.task.ID, MergeCommit: staleMerge,
		Answer: store.FeedbackFixContains, At: feedbackTime(3 * time.Hour)})
	requireOK(t, err)
	if applied {
		t.Fatal("a save for another merge commit applied")
	}
	f.sendStated(4*time.Hour, "abcdef0")
	requireNoReturn(t, x, f.stored(), 0, "answers for a replaced fix task or another merge commit")
}

// runFixReturnClosed proves that a closed report records no return and
// stores no came_back_at: neither an entry that is not later than the
// closing nor a containing answer for it.
func runFixReturnClosed(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "closed")
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "fixed", At: feedbackTime(2 * time.Hour)})
	// An entry that arrived after the recording, last seen before the
	// closing, leaves the report closed.
	entry := f.fixStated("abcdef0")
	entry.FirstSeen, entry.LastSeen = feedbackReportTimePtr(time.Hour), feedbackReportTimePtr(time.Hour)
	f.env.sendReports(t, 3*time.Hour, entry)
	report := f.stored()
	if report.State != store.FeedbackReportClosed || report.InInbox {
		t.Fatalf("the entry reopened the report: %+v", report)
	}
	requireNoReturn(t, x, report, 0, "a containing entry for a closed report")
	// A containing answer saved for a closed report's latest entry.
	other := f.fixStated("abcdef1")
	other.FirstSeen, other.LastSeen = feedbackReportTimePtr(time.Hour), feedbackReportTimePtr(time.Hour)
	f.env.sendReports(t, 4*time.Hour, other)
	if !f.save(store.FeedbackFixContains, "", feedbackTime(5*time.Hour)) {
		t.Fatal("the save for a closed report did not apply")
	}
	report = f.stored()
	if report.State != store.FeedbackReportClosed || report.InInbox {
		t.Fatalf("the save opened the report: %+v", report)
	}
	requireNoReturn(t, x, report, 0, "a containing answer for a closed report")
}

// runFixReturnReopeningEntry proves that an entry later than the closing
// reopens the report and applies the rule in the same transaction: the
// report is open in the Inbox, came_back_at equals the reopening time, and
// the reopened event comes before the came_back event, at one time.
func runFixReturnReopeningEntry(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "reopening")
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "fixed", At: feedbackTime(2 * time.Hour)})
	before := len(reportEvents(t, x))
	entry := f.fixStated("abcdef0")
	entry.FirstSeen, entry.LastSeen = feedbackReportTimePtr(3*time.Hour), feedbackReportTimePtr(3*time.Hour)
	f.env.sendReports(t, 4*time.Hour, entry)
	report := f.stored()
	at := store.EnvironmentTime(feedbackTime(4 * time.Hour))
	if report.State != store.FeedbackReportOpen || report.ReopenedAt == nil || !report.ReopenedAt.Equal(at) || report.ReopenOrigin == nil || report.ReopenOrigin.Source != store.FeedbackSourceReport {
		t.Fatalf("the entry did not reopen the report at %v: %+v", at, report)
	}
	all := reportEvents(t, x)
	added := all[before:]
	if len(added) != 2 || added[0].Kind != store.FeedbackReportReopenedEvent || added[1].Kind != store.FeedbackReportCameBackEvent || !added[0].At.Equal(added[1].At) {
		t.Fatalf("events of a reopening entry that returns=%+v, want reopened then came_back at one time", added)
	}
	requireReportEvent(t, added[0], store.FeedbackReportReopenedEvent, report)
	requireCameBack(t, report, added[1], f.task.ID, at)
}

// runFixReturnPersonReopen proves that a reopening by a person records no
// return, though the four conditions then hold, and that the next entry
// returns the report.
func runFixReturnPersonReopen(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "person")
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "fixed", At: feedbackTime(2 * time.Hour)})
	entry := f.fixStated("abcdef0")
	entry.FirstSeen, entry.LastSeen = feedbackReportTimePtr(time.Hour), feedbackReportTimePtr(time.Hour)
	f.env.sendReports(t, 3*time.Hour, entry)
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActReopen, At: feedbackTime(4 * time.Hour)})
	report := f.stored()
	if report.State != store.FeedbackReportOpen || report.InInbox {
		t.Fatalf("after a person's reopening=%+v, want open and out of the Inbox", report)
	}
	requireNoReturn(t, x, report, 0, "a person's reopening")
	// A save that keeps the stored answer does not make the rule hold.
	f.save(store.FeedbackFixContains, "", feedbackTime(5*time.Hour))
	requireNoReturn(t, x, f.stored(), 0, "a save that keeps the stored answer")
	f.sendStated(6*time.Hour, "abcdef0")
	events := cameBackEvents(t, x)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one", events)
	}
	requireCameBack(t, f.stored(), events[0], f.task.ID, store.EnvironmentTime(feedbackTime(6*time.Hour)))
}

// runFixReturnAnotherFixTask proves that recording another fix task clears
// came_back_at with no event, that an entry that arrived before the new
// recording does not return the report for it, and that the report then
// returns once for the new fix task.
func runFixReturnAnotherFixTask(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "another")
	first := f.task
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.sendStated(time.Hour, "abcdef0")
	if f.stored().CameBackAt == nil {
		t.Fatal("no first return")
	}
	f.replaceFixTask(feedbackTime(2*time.Hour), feedbackCommit("c5"))
	report := f.stored()
	if report.CameBackAt != nil || report.InInbox || len(cameBackEvents(t, x)) != 1 {
		t.Fatalf("after another fix task=%+v, want came_back_at cleared and no event", report)
	}
	// The latest entry arrived before the new recording.
	f.save(store.FeedbackFixContains, "", feedbackTime(3*time.Hour))
	requireNoReturn(t, x, f.stored(), 1, "an answer for an entry before the new fix task")
	f.sendStated(4*time.Hour, "abcdef0")
	events := cameBackEvents(t, x)
	if len(events) != 2 {
		t.Fatalf("came_back events=%+v, want two", events)
	}
	requireCameBack(t, f.stored(), events[1], f.task.ID, store.EnvironmentTime(feedbackTime(4*time.Hour)))
	var payload map[string]string
	requireOK(t, json.Unmarshal(events[0].Payload, &payload))
	if payload["task_id"] != first.ID {
		t.Fatalf("the first return names %q, want %s", payload["task_id"], first.ID)
	}
	// Recording the same fix task again keeps came_back_at.
	f.setFixTask(f.task.ID, feedbackTime(5*time.Hour))
	if f.stored().CameBackAt == nil {
		t.Fatal("recording the same fix task again cleared came_back_at")
	}
}

// runFixReturnNotLive proves that a containing answer returns the report
// while the fix task is not live in the environment: a watcher reports a
// service whose version does not contain the fix, and the report returns.
func runFixReturnNotLive(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "not-live")
	f.env.send(t, 30*time.Minute, feedbackService("api", "abcdef9"))
	f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
	f.sendStated(time.Hour, "abcdef0")
	events := cameBackEvents(t, x)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one while the fix is not live", events)
	}
	requireCameBack(t, f.stored(), events[0], f.task.ID, store.EnvironmentTime(feedbackTime(time.Hour)))
}

// runFixReturnEntryAgainstAnswer runs a containing entry and the save of
// its answer at once. Both are serialized under the report write lock, and
// whichever runs second makes the four conditions hold: exactly one return,
// one event, and the entry's count kept.
func runFixReturnEntryAgainstAnswer(t *testing.T, x Fixture) {
	for round := range 3 {
		before := len(cameBackEvents(t, x))
		f := newFixFixture(t, x, fmt.Sprintf("race-%d", round))
		began := f.stored()
		errs := runConcurrently(
			func() error {
				_, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: began.ID, Latest: began.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains, At: feedbackTime(time.Minute)})
				return err
			},
			func() error {
				return ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour, f.fixStated("abcdef0"))))
			},
		)
		for _, err := range errs {
			requireOK(t, err)
		}
		after := f.stored()
		events := reportCameBackEvents(t, x, f.report.ID)
		if after.Count != began.Count+1 || len(cameBackEvents(t, x)) != before+1 || len(events) != 1 || after.CameBackAt == nil || !after.InInbox {
			t.Fatalf("round %d: count=%d events=%d report=%+v, want the entry kept and one return", round, after.Count, len(events), after)
		}
		// Whichever write runs second makes the return. The entry dates it by
		// its arrival at 1:00:00, and the answer write, whose own time is
		// 0:01:00 plus the lock wait, dates it by that later arrival.
		requireCameBack(t, after, events[0], f.task.ID, store.EnvironmentTime(feedbackTime(time.Hour)))
	}
}

// runFixReturnLateAnswer is the order the review of round 1 named: a newer
// entry with the same stated values wins the write order and reopens the
// report, and then the answer is saved with a time its worker read before
// that entry arrived. The return and its event are dated by the entry's
// arrival, not by the older answer time, so the return is not dated before
// the entry that caused it and equals the reopening's time. The answer keeps
// its own stored time.
func runFixReturnLateAnswer(t *testing.T, x Fixture) {
	f := newFixFixture(t, x, "late-answer")
	f.act(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "fixed", At: feedbackTime(2 * time.Hour)})
	// The entry arrives at 4:00:00, after the closing, and reopens the
	// report. No answer is stored yet, so it returns nothing.
	entry := f.fixStated("abcdef0")
	entry.FirstSeen, entry.LastSeen = feedbackReportTimePtr(3*time.Hour), feedbackReportTimePtr(3*time.Hour)
	f.env.sendReports(t, 4*time.Hour, entry)
	arrived := store.EnvironmentTime(feedbackTime(4 * time.Hour))
	reopened := f.stored()
	if reopened.State != store.FeedbackReportOpen || reopened.ReopenedAt == nil || !reopened.ReopenedAt.Equal(arrived) {
		t.Fatalf("the entry did not reopen the report at %v: %+v", arrived, reopened)
	}
	requireNoReturn(t, x, reopened, 0, "a reopening entry with no answer")
	// The answer carries 1:00:00, a time read before the entry arrived.
	answered := feedbackTime(time.Hour)
	if !f.saveFor(reopened.Latest, store.FeedbackFixContains, "", nil, answered) {
		t.Fatal("the late save did not apply")
	}
	after := f.stored()
	events := reportCameBackEvents(t, x, f.report.ID)
	if len(events) != 1 {
		t.Fatalf("came_back events=%+v, want one", events)
	}
	requireCameBack(t, after, events[0], f.task.ID, arrived)
	if after.ReopenedAt == nil || !after.CameBackAt.Equal(*after.ReopenedAt) {
		t.Fatalf("came_back_at=%v, reopened_at=%v: want the return at the reopening's time", after.CameBackAt, after.ReopenedAt)
	}
	// The answer keeps the save's own time, before the entry's arrival.
	if entries := f.entries(); len(entries) != 1 || entries[0].At.Before(store.EnvironmentTime(answered)) || !entries[0].At.Before(arrived) {
		t.Fatalf("stored answer=%+v, want the save's own time from %v and before %v", entries, store.EnvironmentTime(answered), arrived)
	}
}

// runFixReturnSameWriteTwice runs the same containing entry twice at once,
// and the same containing save twice at once: one return each, one event.
func runFixReturnSameWriteTwice(t *testing.T, x Fixture) {
	for round := range 3 {
		before := len(cameBackEvents(t, x))
		f := newFixFixture(t, x, fmt.Sprintf("entries-%d", round))
		f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute))
		began := f.stored()
		send := func() error {
			return ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour, f.fixStated("abcdef0"))))
		}
		for _, err := range runConcurrently(send, send) {
			requireOK(t, err)
		}
		if after := f.stored(); after.Count != began.Count+2 || len(cameBackEvents(t, x)) != before+1 || after.CameBackAt == nil {
			t.Fatalf("round %d: two entries at once: count=%d events=%d", round, after.Count, len(cameBackEvents(t, x))-before)
		}

		before = len(cameBackEvents(t, x))
		g := newFixFixture(t, x, fmt.Sprintf("saves-%d", round))
		g.sendStated(time.Hour, "abcdef0")
		latest := g.stored().Latest
		save := func() error {
			_, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: g.report.ID, Latest: latest, FixTaskID: g.task.ID, MergeCommit: g.merge, Answer: store.FeedbackFixContains, At: feedbackTime(2 * time.Hour)})
			return err
		}
		for _, err := range runConcurrently(save, save) {
			requireOK(t, err)
		}
		if after := g.stored(); len(cameBackEvents(t, x)) != before+1 || after.CameBackAt == nil || len(g.entries()) != 1 {
			t.Fatalf("round %d: two saves at once: events=%d report=%+v", round, len(cameBackEvents(t, x))-before, after)
		}
	}
}

// runFixReturnAgainstAct runs each write that can return a report against a
// person's act that the return must never outlast: closing the report, and
// recording another fix task. Whichever runs first, the result is that of
// one order, and it is the same for both orders: the act's state stands,
// the report is out of the Inbox, and a closed report or a replaced fix
// task holds no stale return. A return recorded first keeps its one event.
func runFixReturnAgainstAct(t *testing.T, x Fixture) {
	type writer struct {
		name  string
		setup func(f *fixFixture)
		write func(f *fixFixture) error
	}
	writers := []writer{
		{"the answer", func(f *fixFixture) { f.sendStated(time.Hour, "abcdef0") }, func(f *fixFixture) error {
			_, err := x.Backend.SaveFeedbackFixCheck(x.Context, store.FeedbackFixCheckSave{ReportID: f.report.ID, Latest: f.report.Latest, FixTaskID: f.task.ID, MergeCommit: f.merge, Answer: store.FeedbackFixContains, At: feedbackTime(2 * time.Hour)})
			return err
		}},
		{"the entry", func(f *fixFixture) { f.save(store.FeedbackFixContains, "", feedbackTime(time.Minute)) }, func(f *fixFixture) error {
			return ingestErr(x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour, f.fixStated("abcdef0"))))
		}},
	}
	for _, w := range writers {
		for round := range 3 {
			t.Run(fmt.Sprintf("%s against closing %d", w.name, round), func(t *testing.T) {
				f := newFixFixture(t, x, fmt.Sprintf("close-%s-%d", strings.ReplaceAll(w.name, " ", "-"), round))
				w.setup(f)
				f.report = f.stored()
				errs := runConcurrently(
					func() error { return w.write(f) },
					func() error {
						_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: f.report.ID, Reason: "fixed", At: feedbackTime(90 * time.Minute)})
						return err
					},
				)
				for _, err := range errs {
					requireOK(t, err)
				}
				after := f.stored()
				events := reportCameBackEvents(t, x, f.report.ID)
				if after.State != store.FeedbackReportClosed || after.InInbox || len(events) > 1 || (len(events) == 1) != (after.CameBackAt != nil) {
					t.Fatalf("after %s and a close at once: state=%s in_inbox=%v came_back_at=%v events=%d", w.name, after.State, after.InInbox, after.CameBackAt, len(events))
				}
			})
			t.Run(fmt.Sprintf("%s against another fix task %d", w.name, round), func(t *testing.T) {
				f := newFixFixture(t, x, fmt.Sprintf("fix-%s-%d", strings.ReplaceAll(w.name, " ", "-"), round))
				w.setup(f)
				f.report = f.stored()
				other := feedbackMergedTask(t, x, "app", "", feedbackMergeEventAt("merge.confirmed", feedbackCommit("c6"), feedbackTime(-time.Hour)))
				errs := runConcurrently(
					func() error { return w.write(f) },
					func() error {
						_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: f.report.ID, TaskID: other.ID, At: feedbackTime(90 * time.Minute)})
						return err
					},
				)
				for _, err := range errs {
					requireOK(t, err)
				}
				after := f.stored()
				events := reportCameBackEvents(t, x, f.report.ID)
				if after.FixTaskID != other.ID || after.InInbox || after.CameBackAt != nil || len(events) > 1 {
					t.Fatalf("after %s and another fix task at once: fix task=%s in_inbox=%v came_back_at=%v events=%d", w.name, after.FixTaskID, after.InInbox, after.CameBackAt, len(events))
				}
				for _, event := range events {
					var payload map[string]any
					requireOK(t, json.Unmarshal(event.Payload, &payload))
					if payload["task_id"] != f.task.ID {
						t.Fatalf("a return names %v, want the earlier fix task %s", payload["task_id"], f.task.ID)
					}
				}
			})
		}
	}
}
