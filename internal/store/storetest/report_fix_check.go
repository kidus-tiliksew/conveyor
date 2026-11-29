package storetest

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runFeedbackReportFixCheck holds every backend to the fix check rules of
// component-feedback-reports invariants 30 and 31
// (feature-production-feedback-fixes FX-1): the claim at most once a minute,
// the due list, the guarded save, the limit of ten, the drop of an expired
// reason, the discard by another fix task, the arrival time of the latest
// entry, workspace and environment isolation, and the concurrent pairs.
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
	requireOK(t, x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(2*time.Minute, entry)))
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
			func() error { return x.Backend.RecordFeedbackReports(x.Context, f.env.reportBatch(time.Hour, entry)) },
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
