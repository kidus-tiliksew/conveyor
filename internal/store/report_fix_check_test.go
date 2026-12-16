package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func fixCheckCommit(seed string) string { return (seed + strings.Repeat("0", 40))[:40] }

var fixCheckBase = time.Date(2026, 11, 25, 12, 0, 0, 123456789, time.UTC)

func fixCheckReport(latest FeedbackReportVersion, entries ...FeedbackFixCheckEntry) FeedbackReport {
	report := FeedbackReport{ID: "rpt-261125-000001", FixTaskID: "fix-1", Latest: latest}
	if entries != nil {
		report.FixCheck = &FeedbackFixCheck{Entries: entries}
	}
	return report
}

func fixCheckEntry(latest FeedbackReportVersion, merge string, at time.Time) FeedbackFixCheckEntry {
	return FeedbackFixCheckEntry{Stated: FeedbackFixStatedDigest(latest), FixTaskID: "fix-1", MergeCommit: merge, At: EnvironmentTime(at)}
}

// TestFeedbackFixCheckExpiry tests each expiry of invariant 31 at its
// boundary with exact times: an answer is kept for good, a forge failure for
// ten minutes and no shorter than GitHub's retry time, and every other
// reason for 24 hours.
func TestFeedbackFixCheckExpiry(t *testing.T) {
	latest := FeedbackReportVersion{Repository: "app", Commit: "abcdef0"}
	merge := fixCheckCommit("b2")
	at := EnvironmentTime(fixCheckBase)
	later := at.Add(time.Hour)
	cases := []struct {
		name  string
		entry FeedbackFixCheckEntry
		until time.Time
	}{
		{"forge failure", FeedbackFixCheckEntry{Reason: "forge_status"}, at.Add(10 * time.Minute)},
		{"forge failure with an earlier retry time", FeedbackFixCheckEntry{Reason: "forge_request", RetryAt: &at}, at.Add(10 * time.Minute)},
		{"forge failure with a later retry time", FeedbackFixCheckEntry{Reason: "forge_rate_limited", RetryAt: &later}, later},
		{"other reason", FeedbackFixCheckEntry{Reason: FeedbackReasonNoMatch}, at.Add(24 * time.Hour)},
		{"other repository", FeedbackFixCheckEntry{Reason: FeedbackFixReasonOtherRepository}, at.Add(24 * time.Hour)},
		{"no GitHub App", FeedbackFixCheckEntry{Reason: FeedbackReasonNoGitHubApp}, at.Add(24 * time.Hour)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			entry := fixCheckEntry(latest, merge, at)
			entry.Reason, entry.RetryAt = c.entry.Reason, c.entry.RetryAt
			report := fixCheckReport(latest, entry)
			if _, kept := FeedbackFixLookup(report, merge, c.until.Add(-time.Nanosecond)); !kept {
				t.Fatalf("the reason was dropped 1 ns before %v", c.until)
			}
			if FeedbackFixCheckDue(report, merge, c.until.Add(-time.Nanosecond)) {
				t.Fatal("the check was due while the reason is kept")
			}
			if _, kept := FeedbackFixLookup(report, merge, c.until); kept {
				t.Fatalf("the reason was kept at %v", c.until)
			}
			if !FeedbackFixCheckDue(report, merge, c.until) {
				t.Fatal("the check was not due once the reason was dropped")
			}
			applied, changed := ApplyFeedbackFixCheck(report.FixCheck, fixCheckEntry(FeedbackReportVersion{Commit: "1234567"}, merge, c.until), c.until)
			if !changed || len(applied.Entries) != 1 || applied.Entries[0].Stated == entry.Stated {
				t.Fatalf("a save at the drop time kept the dropped reason: %+v", applied.Entries)
			}
		})
	}
	answered := fixCheckEntry(latest, merge, at)
	answered.Answer = FeedbackFixDoesNotContain
	report := fixCheckReport(latest, answered)
	if _, kept := FeedbackFixLookup(report, merge, at.Add(100*365*24*time.Hour)); !kept {
		t.Fatal("an answer was dropped")
	}
}

// TestFeedbackFixCheckLookupKey proves that an entry is used only for the
// stated values, the fix task, and the merge commit it was worked out for,
// and that a blank or malformed merge commit matches nothing.
func TestFeedbackFixCheckLookupKey(t *testing.T) {
	latest := FeedbackReportVersion{Repository: "app", Commit: "abcdef0", Version: "1.2.3"}
	merge := fixCheckCommit("b2")
	entry := fixCheckEntry(latest, merge, fixCheckBase)
	entry.Answer = FeedbackFixContains
	report := fixCheckReport(latest, entry)
	if _, kept := FeedbackFixLookup(report, merge, fixCheckBase); !kept {
		t.Fatal("the matching answer was not used")
	}
	for name, edit := range map[string]func(*FeedbackReport, *string){
		"another repository":   func(r *FeedbackReport, _ *string) { r.Latest.Repository = "web" },
		"another commit":       func(r *FeedbackReport, _ *string) { r.Latest.Commit = "abcdef1" },
		"another version":      func(r *FeedbackReport, _ *string) { r.Latest.Version = "1.2.4" },
		"another fix task":     func(r *FeedbackReport, _ *string) { r.FixTaskID = "fix-2" },
		"another merge commit": func(_ *FeedbackReport, m *string) { *m = fixCheckCommit("c3") },
		"a blank merge commit": func(_ *FeedbackReport, m *string) { *m = "" },
		"a short merge commit": func(_ *FeedbackReport, m *string) { *m = "b2" },
		"no fix task":          func(r *FeedbackReport, _ *string) { r.FixTaskID = "" },
		"no stated values":     func(r *FeedbackReport, _ *string) { r.Latest = FeedbackReportVersion{} },
	} {
		changed, commit := report, merge
		edit(&changed, &commit)
		if _, kept := FeedbackFixLookup(changed, commit, fixCheckBase); kept {
			t.Fatalf("%s: the answer was used", name)
		}
		due := FeedbackFixCheckDue(changed, commit, fixCheckBase)
		wantDue := changed.FixTaskID != "" && FeedbackCommitID(commit) && FeedbackFixStated(changed.Latest)
		if due != wantDue {
			t.Fatalf("%s: due=%v, want %v", name, due, wantDue)
		}
	}
	// The digest separates its parts, so moving text between them changes
	// it.
	if FeedbackFixStatedDigest(FeedbackReportVersion{Repository: "ab", Commit: "c"}) == FeedbackFixStatedDigest(FeedbackReportVersion{Repository: "a", Commit: "bc"}) {
		t.Fatal("two stated triples share a digest")
	}
}

// TestFeedbackFixCheckNextAttempt proves that the next attempt time is never
// less than a minute after the claim, and that the due rule compares the
// exact time with it.
func TestFeedbackFixCheckNextAttempt(t *testing.T) {
	for _, now := range []time.Time{fixCheckBase, EnvironmentTime(fixCheckBase)} {
		next := FeedbackFixCheckNextAttempt(now)
		if next.Before(now.Add(time.Minute)) || !next.Equal(EnvironmentTime(next)) || next.Sub(now.Add(time.Minute)) >= time.Microsecond {
			t.Fatalf("next attempt for %v = %v", now, next)
		}
		report := fixCheckReport(FeedbackReportVersion{Commit: "abcdef0"})
		report.FixCheckNextAttemptAt = &next
		merge := fixCheckCommit("b2")
		if FeedbackFixCheckDue(report, merge, next.Add(-time.Nanosecond)) || !FeedbackFixCheckDue(report, merge, next) {
			t.Fatalf("due at the boundary %v is wrong", next)
		}
	}
}

// TestApplyFeedbackFixCheck covers the merge rule: an answer is kept, a
// reason is replaced, the oldest is dropped beyond ten, and equal times drop
// the one stored first.
func TestApplyFeedbackFixCheck(t *testing.T) {
	merge := fixCheckCommit("b2")
	version := func(i int) FeedbackReportVersion { return FeedbackReportVersion{Commit: fmt.Sprintf("%07x", i+1)} }
	stored := &FeedbackFixCheck{}
	for i := range FeedbackFixCheckMaxEntries {
		entry := fixCheckEntry(version(i), merge, fixCheckBase.Add(time.Duration(i)*time.Second))
		entry.Answer = FeedbackFixDoesNotContain
		next, changed := ApplyFeedbackFixCheck(stored, entry, fixCheckBase.Add(time.Hour))
		if !changed {
			t.Fatalf("entry %d changed nothing", i)
		}
		stored = &next
	}
	// An eleventh entry drops the oldest.
	eleventh := fixCheckEntry(version(10), merge, fixCheckBase.Add(time.Minute))
	eleventh.Answer = FeedbackFixContains
	next, _ := ApplyFeedbackFixCheck(stored, eleventh, fixCheckBase.Add(time.Hour))
	if len(next.Entries) != FeedbackFixCheckMaxEntries || next.Entries[0].Stated != FeedbackFixStatedDigest(version(1)) || next.Entries[9].Stated != eleventh.Stated {
		t.Fatalf("after an eleventh entry=%+v", next.Entries)
	}
	// A reason for an answered key changes nothing.
	failed := fixCheckEntry(version(10), merge, fixCheckBase.Add(2*time.Minute))
	failed.Reason = "forge_status"
	if again, changed := ApplyFeedbackFixCheck(&next, failed, fixCheckBase.Add(time.Hour)); changed || again.Entries[9].Answer != FeedbackFixContains {
		t.Fatalf("a reason replaced an answer: changed=%v %+v", changed, again.Entries[9])
	}
	// An answer replaces a kept reason for the same key, and the newest
	// reason replaces an older one.
	reasonOnly := &FeedbackFixCheck{}
	first := fixCheckEntry(version(0), merge, fixCheckBase)
	first.Reason = FeedbackReasonNoMatch
	held, _ := ApplyFeedbackFixCheck(reasonOnly, first, fixCheckBase)
	replaced := fixCheckEntry(version(0), merge, fixCheckBase.Add(time.Second))
	replaced.Answer = FeedbackFixContains
	held, changed := ApplyFeedbackFixCheck(&held, replaced, fixCheckBase.Add(time.Second))
	if !changed || len(held.Entries) != 1 || held.Entries[0].Answer != FeedbackFixContains {
		t.Fatalf("an answer did not replace the reason: %+v", held.Entries)
	}
	// Equal times drop the entry stored first.
	tied := &FeedbackFixCheck{}
	for i := range FeedbackFixCheckMaxEntries + 1 {
		entry := fixCheckEntry(version(i), merge, fixCheckBase)
		entry.Answer = FeedbackFixContains
		next, _ := ApplyFeedbackFixCheck(tied, entry, fixCheckBase)
		tied = &next
	}
	if len(tied.Entries) != FeedbackFixCheckMaxEntries || tied.Entries[0].Stated != FeedbackFixStatedDigest(version(1)) {
		t.Fatalf("a tie dropped %+v", tied.Entries[0])
	}
}

// TestFeedbackFixCheckDecode proves that a stored check is decoded once and
// checked: a malformed entry proves nothing and is dropped, a value that is
// not a check is none, and at most the newest ten entries are kept.
func TestFeedbackFixCheckDecode(t *testing.T) {
	merge := fixCheckCommit("b2")
	good := fixCheckEntry(FeedbackReportVersion{Commit: "abcdef0"}, merge, fixCheckBase)
	good.Answer = FeedbackFixContains
	bad := []FeedbackFixCheckEntry{
		{Stated: "short", FixTaskID: "fix-1", MergeCommit: merge, Answer: FeedbackFixContains, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "", MergeCommit: merge, Answer: FeedbackFixContains, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: strings.Repeat("x", 256), MergeCommit: merge, Answer: FeedbackFixContains, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: "B2" + merge[2:], Answer: FeedbackFixContains, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Answer: "yes", At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Answer: FeedbackFixContains, Reason: "forge_status", At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Reason: FeedbackReasonPending, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Reason: FeedbackFixReasonNoCommit, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Reason: FeedbackReasonNoMatch, RetryAt: &fixCheckBase, At: fixCheckBase},
		{Stated: good.Stated, FixTaskID: "fix-1", MergeCommit: merge, Answer: FeedbackFixContains},
	}
	check := ParseFeedbackFixCheck([]byte(FeedbackFixCheckJSON(FeedbackFixCheck{Entries: append(bad, good)})))
	if check == nil || len(check.Entries) != 1 || check.Entries[0].Stated != good.Stated {
		t.Fatalf("decoded check=%+v, want only the well-formed entry", check)
	}
	for _, raw := range []string{"", "null", "[]", `"text"`, `{"entries":"x"}`} {
		if decoded := ParseFeedbackFixCheck([]byte(raw)); decoded != nil && len(decoded.Entries) != 0 {
			t.Fatalf("%q decoded to %+v", raw, decoded)
		}
	}
	many := FeedbackFixCheck{}
	for i := range 12 {
		entry := fixCheckEntry(FeedbackReportVersion{Commit: fmt.Sprintf("%07x", i+1)}, merge, fixCheckBase)
		entry.Answer = FeedbackFixContains
		many.Entries = append(many.Entries, entry)
	}
	if decoded := ParseFeedbackFixCheck([]byte(FeedbackFixCheckJSON(many))); len(decoded.Entries) != FeedbackFixCheckMaxEntries || decoded.Entries[0].Stated != many.Entries[2].Stated {
		t.Fatalf("decoded %d entries starting %s", len(decoded.Entries), decoded.Entries[0].Stated)
	}
	// A save normalizes its times and refuses what a read would drop.
	if _, err := NormalizeFeedbackFixCheckSave(FeedbackFixCheckSave{ReportID: "r", Latest: FeedbackReportVersion{Commit: "abcdef0"}, FixTaskID: "fix-1", MergeCommit: merge, Reason: FeedbackReasonPending, At: fixCheckBase}); err == nil {
		t.Fatal("a pending reason was accepted")
	}
	entry, err := NormalizeFeedbackFixCheckSave(FeedbackFixCheckSave{ReportID: "r", Latest: FeedbackReportVersion{Commit: "abcdef0"}, FixTaskID: "fix-1", MergeCommit: merge, Reason: "forge_status", RetryAt: &fixCheckBase, At: fixCheckBase})
	if err != nil || !entry.At.Equal(EnvironmentTime(fixCheckBase).Add(time.Microsecond)) || entry.At.Before(fixCheckBase) || !entry.RetryAt.Equal(EnvironmentTime(fixCheckBase).Add(time.Microsecond)) || entry.RetryAt.Before(fixCheckBase) {
		t.Fatalf("normalized entry=%+v err=%v", entry, err)
	}
}

// TestFeedbackFixSaveHolds covers the save guard: the stated values, the
// fix task, the merged state, and the merge commit must all still hold.
func TestFeedbackFixSaveHolds(t *testing.T) {
	latest := FeedbackReportVersion{Repository: "app", Commit: "abcdef0"}
	merge := fixCheckCommit("b2")
	report := fixCheckReport(latest)
	save := FeedbackFixCheckSave{ReportID: report.ID, Latest: latest, FixTaskID: "fix-1", MergeCommit: merge}
	if !FeedbackFixSaveHolds(report, save, true, merge) {
		t.Fatal("a current save did not hold")
	}
	newer := report
	newer.Latest.Commit = "abcdef1"
	other := report
	other.FixTaskID = "fix-2"
	for name, holds := range map[string]bool{
		"a newer entry":          FeedbackFixSaveHolds(newer, save, true, merge),
		"another fix task":       FeedbackFixSaveHolds(other, save, true, merge),
		"a changed merge commit": FeedbackFixSaveHolds(report, save, true, fixCheckCommit("c3")),
		"no merge commit":        FeedbackFixSaveHolds(report, save, true, ""),
		"not merged":             FeedbackFixSaveHolds(report, save, false, merge),
	} {
		if holds {
			t.Fatalf("the save held against %s", name)
		}
	}
}

// TestFeedbackFixCheckActivitySignature proves the signature rule of the
// report record (component-web-task-surfaces invariant 18;
// feature-production-feedback-fixes FX-1): the columns only the fix check
// writes are left out, and the arrival time of the latest entry and
// came_back_at stay in, on the memory backend as the durable backends hash
// their columns.
func TestFeedbackFixCheckActivitySignature(t *testing.T) {
	var excluded []string
	for _, table := range ActivityValidationTables {
		if table.Name == "feedback_reports" {
			excluded = table.Exclude
		}
	}
	for _, column := range []string{"fix_check_answers", "fix_check_next_attempt_at"} {
		if !slicesContains(excluded, column) {
			t.Fatalf("the signature hashes %s", column)
		}
	}
	for _, column := range []string{"latest_arrived_at", "came_back_at"} {
		if slicesContains(excluded, column) {
			t.Fatalf("the signature leaves out %s", column)
		}
	}
	backend := NewVolatileBackend()
	t.Cleanup(backend.Close)
	m := backend.(*volatileMemory)
	ctx := WithWorkspace(t.Context(), "alpha")
	scope := memoryScopedKey{workspace: "alpha", id: "env-1"}
	report := FeedbackReport{ID: "rpt-261125-000001", EnvironmentID: "env-1", Key: "crash", Kind: FeedbackReportError, Summary: "s", Count: 1, State: FeedbackReportOpen, FixTaskID: "fix-1"}
	put := func(edit func(*FeedbackReport)) string {
		t.Helper()
		edit(&report)
		m.mu.Lock()
		m.feedbackReportState.reports[scope] = map[string]FeedbackReport{report.Key: cloneFeedbackReport(report)}
		m.mu.Unlock()
		validation, err := m.ReadActivityValidation(ctx, fixCheckBase)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(validation.Signature)
	}
	base := put(func(*FeedbackReport) {})
	merge := fixCheckCommit("b2")
	entry := fixCheckEntry(FeedbackReportVersion{Commit: "abcdef0"}, merge, fixCheckBase)
	entry.Answer = FeedbackFixContains
	next := fixCheckBase.Add(time.Minute)
	if got := put(func(r *FeedbackReport) {
		r.FixCheck, r.FixCheckNextAttemptAt = &FeedbackFixCheck{Entries: []FeedbackFixCheckEntry{entry}}, &next
	}); got != base {
		t.Fatal("the fix check's columns changed the signature")
	}
	arrived := fixCheckBase
	withArrival := put(func(r *FeedbackReport) { r.LatestArrivedAt = &arrived })
	if withArrival == base {
		t.Fatal("the arrival time of the latest entry left the signature unchanged")
	}
	cameBack := fixCheckBase.Add(time.Hour)
	if got := put(func(r *FeedbackReport) { r.CameBackAt = &cameBack }); got == withArrival {
		t.Fatal("came_back_at left the signature unchanged")
	}
}

func slicesContains(values []string, value string) bool {
	for _, held := range values {
		if held == value {
			return true
		}
	}
	return false
}

// TestFeedbackFixCheckContendedClaimAndSave proves on the memory backend that
// a claim and a save that wait for the report write lock decide and record
// at the moment they hold it: the next attempt time is a minute after a
// moment no earlier than the end of the wait, and the saved entry's time is
// no earlier than it. The durable backends prove the same in their own
// integration tests.
func TestFeedbackFixCheckContendedClaimAndSave(t *testing.T) {
	backend := NewVolatileBackend()
	t.Cleanup(backend.Close)
	m := backend.(*volatileMemory)
	ctx := WithActor(WithWorkspace(t.Context(), "alpha"), SystemActor())
	merge := fixCheckCommit("b2")
	latest := FeedbackReportVersion{Repository: "app", Commit: "abcdef0"}
	scope := memoryScopedKey{workspace: "alpha", id: "env-1"}
	report := FeedbackReport{ID: "rpt-261125-000001", EnvironmentID: "env-1", Key: "crash", Kind: FeedbackReportError, Summary: "s", Count: 1, State: FeedbackReportOpen, FixTaskID: "fix-1", Latest: latest}
	m.mu.Lock()
	m.feedbackReportState.reports[scope] = map[string]FeedbackReport{report.Key: report}
	m.feedbackReportState.byID[memoryScopedKey{workspace: "alpha", id: report.ID}] = feedbackReportLocation{scope: scope, key: report.Key}
	m.tasks["fix-1"] = core.Task{ID: "fix-1", Workspace: "alpha", State: core.TaskMerged}
	m.events["fix-1"] = []core.Event{{ID: 1, TaskID: "fix-1", Kind: "merge.confirmed", At: fixCheckBase, Payload: core.JSONPayload(map[string]any{"merge_commit_sha": merge})}}
	m.mu.Unlock()
	const held = 200 * time.Millisecond
	contended := func(call func()) time.Time {
		t.Helper()
		started := make(chan time.Time, 1)
		m.feedbackFixWaitStart = func() time.Time {
			at := time.Now()
			started <- at
			return at
		}
		m.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			call()
		}()
		waited := <-started
		time.Sleep(held)
		least := fixCheckBase.Add(time.Since(waited))
		m.mu.Unlock()
		<-done
		return least
	}
	now := fixCheckBase
	var claimed FeedbackReport
	var ok bool
	var claimErr error
	claimLeast := contended(func() {
		claimed, ok, claimErr = m.ClaimFeedbackFixCheck(ctx, FeedbackFixCheckClaim{ReportID: report.ID, FixTaskID: "fix-1", MergeCommit: merge, Now: now})
	})
	if claimErr != nil || !ok || claimed.FixCheckNextAttemptAt == nil {
		t.Fatalf("contended claim=%+v ok=%v err=%v", claimed.FixCheckNextAttemptAt, ok, claimErr)
	}
	if least := claimLeast.Add(time.Minute); claimed.FixCheckNextAttemptAt.Before(least) {
		t.Fatalf("next attempt %v is earlier than a minute after the end of the wait (%v): the claim read its time before the lock", claimed.FixCheckNextAttemptAt, least)
	}
	var applied bool
	var saveErr error
	saveLeast := contended(func() {
		applied, saveErr = m.SaveFeedbackFixCheck(ctx, FeedbackFixCheckSave{ReportID: report.ID, Latest: latest, FixTaskID: "fix-1", MergeCommit: merge, Reason: "forge_status", At: now})
	})
	if saveErr != nil || !applied {
		t.Fatalf("contended save applied=%v err=%v", applied, saveErr)
	}
	m.mu.RLock()
	stored := cloneFeedbackReport(m.feedbackReportState.reports[scope][report.Key])
	m.mu.RUnlock()
	if stored.FixCheck == nil || len(stored.FixCheck.Entries) != 1 || stored.FixCheck.Entries[0].At.Before(EnvironmentTime(saveLeast)) {
		t.Fatalf("saved entry=%+v, want a time no earlier than the end of the wait %v", stored.FixCheck, saveLeast)
	}
}
