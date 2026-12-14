package notifications

// Digest deadlines, flush, pruning, and the marking call
// (req-operator-notifications AC-2.2, AC-2.3, AC-3.3, AC-3.4;
// component-operator-notifications invariants 7, 9, 10, and 11, State and
// failure). Failure messages print fixed labels and counts.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestNextDigestWindowTable(t *testing.T) {
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 8, h, m, s, 0, time.UTC) }
	cases := []struct {
		label   string
		now     time.Time
		cadence string
		hour    int
		want    time.Time
		key     string
	}{
		{"hourly mid hour", at(10, 30, 0), CadenceHourly, 0, at(11, 0, 0), "hourly@2026-12-08T11Z"},
		{"hourly exactly on the hour is strictly later", at(10, 0, 0), CadenceHourly, 0, at(11, 0, 0), "hourly@2026-12-08T11Z"},
		{"hourly last second of the day", at(23, 59, 59), CadenceHourly, 0, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), "hourly@2026-12-09T00Z"},
		{"daily before the hour", at(8, 59, 59), CadenceDaily, 9, at(9, 0, 0), "daily@2026-12-08T09Z"},
		{"daily exactly at the hour is tomorrow", at(9, 0, 0), CadenceDaily, 9, time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC), "daily@2026-12-09T09Z"},
		{"daily after the hour", at(10, 0, 0), CadenceDaily, 9, time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC), "daily@2026-12-09T09Z"},
		{"daily hour 0", at(10, 0, 0), CadenceDaily, 0, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), "daily@2026-12-09T00Z"},
		{"daily hour 23", at(10, 0, 0), CadenceDaily, 23, at(23, 0, 0), "daily@2026-12-08T23Z"},
		{"a non-UTC clock is read in UTC", time.Date(2026, 12, 8, 4, 30, 0, 0, time.FixedZone("x", -6*3600)), CadenceHourly, 0, at(11, 0, 0), "hourly@2026-12-08T11Z"},
		{"an unknown cadence reads as daily", at(10, 0, 0), "weekly", 9, time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC), "daily@2026-12-09T09Z"},
	}
	for _, c := range cases {
		got, key := NextDigestWindow(c.now, c.cadence, c.hour)
		if !got.Equal(c.want) || key != c.key {
			t.Errorf("%s: got %s %s, want %s %s", c.label, got.Format(time.RFC3339), key, c.want.Format(time.RFC3339), c.key)
		}
	}
}

// digestFixture is one person, "op", with digest entries in two workspaces.
type digestFixture struct {
	st      *fakeStore
	q       *fakeQueue
	service *Router
	open    map[string]bool // subject ID -> still open
	readErr error
}

func newDigestFixture(t *testing.T) *digestFixture {
	t.Helper()
	f := &digestFixture{st: newFakeStore(), q: &fakeQueue{}, open: map[string]bool{}}
	f.st.member("alpha", "op", "op@example.test", core.WorkspaceRoleOperator)
	f.st.member("beta", "op", "op@example.test", core.WorkspaceRoleOperator)
	f.service, _ = newTestService(f.st, f.q)
	f.service.Subjects = func(_ context.Context, entry store.NotificationDigestEntry) (SubjectStatus, error) {
		if f.readErr != nil {
			return SubjectStatus{}, f.readErr
		}
		return SubjectStatus{Open: f.open[entry.SubjectID]}, nil
	}
	return f
}

func (f *digestFixture) entry(id, workspace, category, subjectType, subject string, due time.Time) {
	f.st.entries = append(f.st.entries, store.NotificationDigestEntry{
		ID: id, UserID: "op", WorkspaceID: workspace, Category: category,
		SourceEventKey: workspace + ":" + subjectType + ":" + subject + ":" + id,
		SubjectType:    subjectType, SubjectID: subject, Title: "Title " + id, Summary: "Summary " + id,
		TargetPath: "/w/" + workspace + "/tasks/" + subject, CreatedAt: due.Add(-time.Hour), DeliverAfter: due,
	})
}

func (f *digestFixture) args(workspace string) queue.NotificationDigestArgs {
	return queue.NotificationDigestArgs{WorkspaceID: workspace, UserID: "op", WindowKey: "hourly@2026-12-08T10Z", DeliverAfter: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
}

func (f *digestFixture) delivered() []string {
	var out []string
	for _, entry := range f.st.entries {
		if entry.DeliveredAt != nil {
			out = append(out, entry.ID)
		}
	}
	return out
}

func TestFlushDigestConsolidatesAcrossWorkspaces(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("e1", "beta", CategoryFeedback, SubjectFeedbackReport, "rpt-1", due)
	f.entry("e2", "alpha", CategoryProposals, SubjectDecision, "DEC-1", due)
	f.entry("e3", "alpha", CategoryCompletions, SubjectTask, "t9", due)
	f.entry("later", "alpha", CategoryProposals, SubjectDecision, "DEC-2", due.Add(2*time.Hour))
	f.open["rpt-1"], f.open["DEC-1"], f.open["DEC-2"] = true, true, true
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	jobs := f.q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("digest emails = %d, want 1", len(jobs))
	}
	email := jobs[0].args.(queue.EmailSendArgs)
	if jobs[0].key != "digest:op:hourly@2026-12-08T10Z" || email.RecipientUserID != "op" || email.To != "op@example.test" {
		t.Fatalf("digest email key or recipient is wrong")
	}
	if !slices.Equal(email.RecipientWorkspaceIDs, []string{"alpha", "beta"}) {
		t.Fatalf("digest email names %d workspaces, want both represented workspaces", len(email.RecipientWorkspaceIDs))
	}
	if !slices.Equal(f.delivered(), []string{"e1", "e2", "e3"}) {
		t.Fatalf("delivered entries = %v, want the three due entries", f.delivered())
	}
	alpha, beta := strings.Index(email.Text, "Name of alpha"), strings.Index(email.Text, "Name of beta")
	proposals, completions := strings.Index(email.Text, "Proposals"), strings.Index(email.Text, "Completions")
	if alpha < 0 || beta < alpha || proposals < alpha || completions < proposals || completions > beta {
		t.Fatalf("digest text is not grouped by workspace and then category")
	}
	if strings.Contains(email.Text, "Title later") || !strings.Contains(email.HTML, "Title e1") {
		t.Fatalf("digest holds an entry that is not due, or lacks a due one")
	}
	if !strings.Contains(email.Subject, "3 items") {
		t.Fatalf("digest subject does not count the items")
	}
}

func TestFlushDigestPrunesAndSuppressesEmpty(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("resolved", "alpha", CategoryApprovals, SubjectTask, "t1", due)
	f.entry("closed", "alpha", CategoryFeedback, SubjectFeedbackReport, "rpt-closed", due)
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	if len(f.q.ofKind("email_send")) != 0 {
		t.Fatalf("an all-resolved digest sent an email")
	}
	if len(f.delivered()) != 2 {
		t.Fatalf("resolved entries were not marked delivered")
	}
}

func TestFlushDigestDropsRevokedWorkspaceAndInactivePerson(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("kept", "alpha", CategoryCompletions, SubjectTask, "t1", due)
	f.entry("revoked", "gamma", CategoryCompletions, SubjectTask, "t2", due)
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	jobs := f.q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("digest emails = %d, want 1", len(jobs))
	}
	email := jobs[0].args.(queue.EmailSendArgs)
	if strings.Contains(email.Text, "Title revoked") || !slices.Equal(email.RecipientWorkspaceIDs, []string{"alpha"}) {
		t.Fatalf("an entry of a workspace the person can no longer view was sent")
	}
	if len(f.delivered()) != 2 {
		t.Fatalf("the revoked entry was not marked delivered with the others")
	}

	g := newDigestFixture(t)
	g.entry("e1", "alpha", CategoryCompletions, SubjectTask, "t1", due)
	g.st.inactive["op"] = true
	if err := g.service.FlushDigest(t.Context(), "alpha", g.args("alpha")); err != nil || len(g.q.jobs) != 0 {
		t.Fatalf("a deactivated account got a digest")
	}
}

func TestFlushDigestCompetingWorkersSendOnce(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("a1", "alpha", CategoryCompletions, SubjectTask, "t1", due)
	f.entry("b1", "beta", CategoryCompletions, SubjectTask, "t2", due)
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("first flush returned an error")
	}
	if err := f.service.FlushDigest(t.Context(), "beta", f.args("beta")); err != nil {
		t.Fatalf("second flush returned an error")
	}
	if got := len(f.q.ofKind("email_send")); got != 1 {
		t.Fatalf("two workers that load the same entries sent %d emails, want 1", got)
	}
}

// markOnly wraps the fake so the marking call returns only some IDs, as when
// a competing worker marked the others first.
type markOnly struct {
	*fakeStore
	allowed []string
}

func (m markOnly) MarkNotificationDigestEntriesDelivered(ctx context.Context, userID string, ids []string, at time.Time) ([]string, error) {
	var kept []string
	for _, id := range ids {
		if slices.Contains(m.allowed, id) {
			kept = append(kept, id)
		}
	}
	return m.fakeStore.MarkNotificationDigestEntriesDelivered(ctx, userID, kept, at)
}

func TestFlushDigestUsesOnlyReturnedMarkedIDs(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("mine", "alpha", CategoryCompletions, SubjectTask, "t1", due)
	f.entry("theirs", "alpha", CategoryCompletions, SubjectTask, "t2", due)
	f.service.Store = markOnly{fakeStore: f.st, allowed: []string{"mine"}}
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	jobs := f.q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("digest emails = %d, want 1", len(jobs))
	}
	email := jobs[0].args.(queue.EmailSendArgs)
	if !strings.Contains(email.Text, "Title mine") || strings.Contains(email.Text, "Title theirs") {
		t.Fatalf("the email holds an entry that this call did not mark")
	}
}

func TestFlushDigestReadFailuresAndLosses(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		label       string
		breakIt     func(*digestFixture)
		wantErr     bool
		wantMarked  int
		wantEmails  int
		wantLogLine bool
	}{
		{"a subject read error retries with nothing marked", func(f *digestFixture) { f.readErr = errors.New("read failed") }, true, 0, 0, false},
		{"an identity read error retries with nothing marked", func(f *digestFixture) { f.st.identityErr = errors.New("read failed") }, true, 0, 0, false},
		{"a list read error retries", func(f *digestFixture) { f.st.listErr = errors.New("read failed") }, true, 0, 0, false},
		{"a marking error retries", func(f *digestFixture) { f.st.markErr = errors.New("write failed") }, true, 0, 0, false},
		{"an enqueue failure after marking loses the entries", func(f *digestFixture) { f.q.err = errors.New("queue down") }, false, 1, 0, true},
	}
	for _, c := range cases {
		f := newDigestFixture(t)
		var logs []string
		f.service.Logf = func(format string, _ ...any) { logs = append(logs, format) }
		f.entry("e1", "alpha", CategoryApprovals, SubjectTask, "t1", due)
		f.open["t1"] = true
		c.breakIt(f)
		err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha"))
		if (err != nil) != c.wantErr {
			t.Errorf("%s: error = %v, want error %v", c.label, err != nil, c.wantErr)
		}
		if err != nil && strings.Contains(err.Error(), "read failed") {
			t.Errorf("%s: the returned error carries read text", c.label)
		}
		if got := len(f.delivered()); got != c.wantMarked {
			t.Errorf("%s: marked = %d, want %d", c.label, got, c.wantMarked)
		}
		if got := len(f.q.ofKind("email_send")); got != c.wantEmails {
			t.Errorf("%s: emails = %d, want %d", c.label, got, c.wantEmails)
		}
		if (len(logs) > 0) != c.wantLogLine {
			t.Errorf("%s: log lines = %d", c.label, len(logs))
		}
		// A retry after the loss sends nothing for the marked entries.
		f.q.err = nil
		if c.wantMarked > 0 {
			_ = f.service.FlushDigest(t.Context(), "alpha", f.args("alpha"))
			if len(f.q.ofKind("email_send")) != 0 {
				t.Errorf("%s: a marked entry was sent again", c.label)
			}
		}
	}
}

func TestFlushDigestJobDataTable(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	refused := []struct {
		label    string
		envelope string
		edit     func(*queue.NotificationDigestArgs)
	}{
		{"no envelope workspace", "", func(*queue.NotificationDigestArgs) {}},
		{"data names another workspace", "beta", func(*queue.NotificationDigestArgs) {}},
		{"no data workspace", "alpha", func(a *queue.NotificationDigestArgs) { a.WorkspaceID = "" }},
		{"no person", "alpha", func(a *queue.NotificationDigestArgs) { a.UserID = "" }},
		{"no window", "alpha", func(a *queue.NotificationDigestArgs) { a.WindowKey = "" }},
	}
	for _, c := range refused {
		f := newDigestFixture(t)
		f.entry("e1", "alpha", CategoryCompletions, SubjectTask, "t1", due)
		args := f.args("alpha")
		c.edit(&args)
		if err := f.service.FlushDigest(t.Context(), c.envelope, args); err != nil || f.st.count() != 0 || len(f.q.jobs) != 0 {
			t.Errorf("%s: the job was not completed before any read", c.label)
		}
	}
	accepted := newDigestFixture(t)
	accepted.entry("e1", "alpha", CategoryCompletions, SubjectTask, "t1", due)
	if err := accepted.service.FlushDigest(t.Context(), "alpha", accepted.args("alpha")); err != nil || len(accepted.q.jobs) != 1 {
		t.Fatal("valid job data did not flush")
	}

	f := newDigestFixture(t)
	early := f.args("alpha")
	early.DeliverAfter = testNow.Add(10 * time.Minute)
	err := f.service.FlushDigest(t.Context(), "alpha", early)
	var snooze *queue.SnoozeError
	if !errors.As(err, &snooze) || snooze.Duration != 10*time.Minute || f.st.count() != 0 {
		t.Fatalf("an early run did not snooze until the deadline with no read")
	}
}

// liveSubjects is the digest subject check over a fixed live occurrence per
// task, with the store's identity rule (StoreSubjects).
func liveSubjects(live map[string][2]string) SubjectCheck {
	return StoreSubjects(subjectReader{}, func(_ context.Context, taskID string) (string, string, error) {
		current := live[taskID]
		return current[0], current[1], nil
	}, nil)
}

func taskEntryAt(id, workspace, taskID, reason, occurrence string, created, due time.Time) store.NotificationDigestEntry {
	return store.NotificationDigestEntry{ID: id, UserID: "op", WorkspaceID: workspace, Category: CategoryApprovals,
		SourceEventKey: workspace + ":" + TaskEventKey(taskID, reason, occurrence), SubjectType: SubjectTask, SubjectID: taskID,
		Title: "Title " + id, CreatedAt: created, DeliverAfter: due}
}

// A plan gate opened and closed, and a later plan gate opened whose actor
// is the recipient, so it made no entry for them. The old entry has the same
// reason as the live wait but not its occurrence, and is dropped (review
// finding 1; req-operator-notifications AC-2.3).
func TestFlushDigestDropsAReplacedWaitWithNoNewerEntry(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.st.entries = append(f.st.entries, taskEntryAt("old", "alpha", "t1", "plan_approval", "event-1", due.Add(-time.Hour), due))
	f.service.Subjects = liveSubjects(map[string][2]string{"t1": {"plan_approval", "event-9"}})
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	if len(f.q.ofKind("email_send")) != 0 {
		t.Fatalf("a replaced wait was sent as if it were still open")
	}
	if len(f.delivered()) != 1 {
		t.Fatalf("the replaced entry was not marked delivered")
	}
}

// With both the old and the live occurrence due, only the live one is sent.
func TestFlushDigestKeepsOnlyTheLiveTaskOccurrence(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.st.entries = append(f.st.entries,
		taskEntryAt("old", "alpha", "t1", "plan_approval", "event-1", due.Add(-2*time.Hour), due),
		taskEntryAt("new", "alpha", "t1", "plan_approval", "event-9", due.Add(-time.Hour), due))
	f.service.Subjects = liveSubjects(map[string][2]string{"t1": {"plan_approval", "event-9"}})
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	email := f.q.ofKind("email_send")[0].args.(queue.EmailSendArgs)
	if strings.Contains(email.Text, "Title old") || !strings.Contains(email.Text, "Title new") {
		t.Fatalf("an older wait of the same reason on the same task stayed in the digest")
	}
}

// subjectReader is a fixed SubjectReader for StoreSubjects.
type subjectReader struct {
	requirement core.RequirementVersion
	design      core.SystemDesignVersion
	decision    core.Decision
	report      store.FeedbackReport
	details     store.FeedbackReportDetails
	err         error
	reason      string
	occurrence  string
	openDrift   bool
	missingTask bool
}

func (r subjectReader) GetRequirementVersion(context.Context, string, int) (core.RequirementVersion, error) {
	return r.requirement, r.err
}
func (r subjectReader) GetSystemDesignVersion(context.Context, string, int) (core.SystemDesignVersion, error) {
	return r.design, r.err
}
func (r subjectReader) GetDecision(context.Context, string) (core.Decision, error) {
	return r.decision, r.err
}
func (r subjectReader) ReadFeedbackReport(context.Context, string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	return r.report, r.details, r.err
}

func TestStoreSubjectsTable(t *testing.T) {
	taskEntry := func(reason string) store.NotificationDigestEntry {
		return store.NotificationDigestEntry{WorkspaceID: "ws", SubjectType: SubjectTask, SubjectID: "t1", SourceEventKey: "ws:" + TaskEventKey("t1", reason, "event-3")}
	}
	noOccurrence := store.NotificationDigestEntry{WorkspaceID: "ws", SubjectType: SubjectTask, SubjectID: "t1", SourceEventKey: "ws:task:t1:plan_approval"}
	stallEntry := store.NotificationDigestEntry{WorkspaceID: "ws", SubjectType: SubjectTask, SubjectID: "t1", SourceEventKey: "ws:" + TaskEventKey("t1", ReasonStalled, StallOccurrence("o1", 7))}
	cases := []struct {
		label  string
		reader subjectReader
		entry  store.NotificationDigestEntry
		want   bool
	}{
		{"task still waits on the same occurrence", subjectReader{reason: "plan_approval", occurrence: "event-3"}, taskEntry("plan_approval"), true},
		{"a later wait of the same reason replaced it", subjectReader{reason: "plan_approval", occurrence: "event-9"}, taskEntry("plan_approval"), false},
		{"task moved on", subjectReader{reason: "working"}, taskEntry("plan_approval"), false},
		{"parked task still in the same park", subjectReader{reason: ReasonParked, occurrence: "event-3"}, taskEntry(ReasonParked), true},
		{"parked task recovered and parked again", subjectReader{reason: ReasonParked, occurrence: "event-12"}, taskEntry(ReasonParked), false},
		{"task no longer exists", subjectReader{missingTask: true}, taskEntry(ReasonParked), false},
		{"a key with no occurrence", subjectReader{reason: "plan_approval", occurrence: "event-3"}, noOccurrence, false},
		{"task still stalled on the stored order", subjectReader{reason: ReasonStalled, occurrence: liveStall("o1")}, stallEntry, true},
		{"task stalled on another order", subjectReader{reason: ReasonStalled, occurrence: liveStall("o2")}, stallEntry, false},
		{"task no longer stalled", subjectReader{reason: "working"}, stallEntry, false},
		{"pending requirement", subjectReader{requirement: core.RequirementVersion{}}, store.NotificationDigestEntry{SubjectType: SubjectRequirement, SubjectID: VersionedSubject("req-1", 2)}, true},
		{"confirmed requirement", subjectReader{requirement: core.RequirementVersion{Confirmed: true}}, store.NotificationDigestEntry{SubjectType: SubjectRequirement, SubjectID: VersionedSubject("req-1", 2)}, false},
		{"retired requirement", subjectReader{requirement: core.RequirementVersion{Retired: true}}, store.NotificationDigestEntry{SubjectType: SubjectRequirement, SubjectID: VersionedSubject("req-1", 2)}, false},
		{"pending design", subjectReader{}, store.NotificationDigestEntry{SubjectType: SubjectSystemDesign, SubjectID: VersionedSubject("component-x", 3)}, true},
		{"dismissed design", subjectReader{design: core.SystemDesignVersion{Dismissed: true}}, store.NotificationDigestEntry{SubjectType: SubjectSystemDesign, SubjectID: VersionedSubject("component-x", 3)}, false},
		{"proposed decision", subjectReader{decision: core.Decision{Status: core.DecisionProposed}}, store.NotificationDigestEntry{SubjectType: SubjectDecision, SubjectID: "DEC-1"}, true},
		{"confirmed decision", subjectReader{decision: core.Decision{Status: core.DecisionConfirmed}}, store.NotificationDigestEntry{SubjectType: SubjectDecision, SubjectID: "DEC-1"}, false},
		{"open drift", subjectReader{openDrift: true}, store.NotificationDigestEntry{SubjectType: SubjectDrift, SubjectID: "d1"}, true},
		{"resolved drift", subjectReader{}, store.NotificationDigestEntry{SubjectType: SubjectDrift, SubjectID: "d1"}, false},
		{"open report", subjectReader{report: store.FeedbackReport{State: store.FeedbackReportOpen}}, store.NotificationDigestEntry{SubjectType: SubjectFeedbackReport, SubjectID: "rpt-1"}, true},
		{"closed report", subjectReader{report: store.FeedbackReport{State: store.FeedbackReportClosed}}, store.NotificationDigestEntry{SubjectType: SubjectFeedbackReport, SubjectID: "rpt-1"}, false},
		{"malformed versioned subject", subjectReader{}, store.NotificationDigestEntry{SubjectType: SubjectRequirement, SubjectID: "req-1"}, false},
	}
	for _, c := range cases {
		reader := c.reader
		check := StoreSubjects(reader, func(context.Context, string) (string, string, error) {
			if reader.missingTask {
				return "", "", store.ErrNotFound
			}
			return reader.reason, reader.occurrence, nil
		}, func(context.Context, string) (bool, error) { return reader.openDrift, nil })
		got, err := check(t.Context(), c.entry)
		if err != nil || got.Open != c.want {
			t.Errorf("%s: open=%v err=%v, want %v", c.label, got.Open, err != nil, c.want)
		}
		if got.Feedback != nil && (c.entry.SubjectType != SubjectFeedbackReport || !got.Open) {
			t.Errorf("%s: a row copy came with a subject that is not an open report", c.label)
		}
	}
	failing := StoreSubjects(subjectReader{err: errors.New("read failed")}, nil, nil)
	if _, err := failing(t.Context(), store.NotificationDigestEntry{SubjectType: SubjectDecision, SubjectID: "DEC-1"}); err == nil {
		t.Fatalf("a read error read as a closed subject")
	}
}

// stallEntryAt is a stored stalled entry of task t1 in workspace alpha.
func stallEntryAt(id, occurrence string, created, due time.Time) store.NotificationDigestEntry {
	return store.NotificationDigestEntry{ID: id, UserID: "op", WorkspaceID: "alpha", Category: CategoryFailures,
		SourceEventKey: "alpha:" + TaskEventKey("t1", ReasonStalled, occurrence), SubjectType: SubjectTask, SubjectID: "t1",
		Title: "Stored title " + id, Summary: "Stored summary " + id, CreatedAt: created, DeliverAfter: due}
}

// The digest shows a task stalled now once, on the work order it is stalled
// on now, described by its current stall; older entries for that order fold
// into the line, and entries for an order no longer stalled are dropped.
// Every loaded entry is marked delivered (operator decision of 2026-12-08
// 05:40:56Z; review finding 1, round 3: "Test both replacements and a
// continuous stall across a task state change. Verify that only the live
// entry reaches the rendered digest"; approved plan, flush: "mark every
// loaded row delivered in one conditional store call, including excluded
// rows").
func TestFlushDigestFoldsStallsIntoTheCurrentStall(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	first := StallOccurrence("o-1", 3)
	later := StallOccurrence("o-1", 9)
	run := ClaimFailureOccurrence(core.WorkOrderClaimFailure{WorkOrderID: "o-1", FirstFailedAt: due.Add(-5 * time.Hour)})
	stalled := func(order, reason string) TaskState {
		return TaskState{Workspace: "alpha", Title: "Live title", State: core.TaskRunning, Reason: ReasonStalled, OrderID: order, StallReason: reason}
	}
	cases := []struct {
		label       string
		entries     []store.NotificationDigestEntry
		live        TaskState
		wantSummary string
	}{
		{"a stall that ended without a claim, and a later stall of the same order",
			[]store.NotificationDigestEntry{stallEntryAt("s1", first, due.Add(-3*time.Hour), due), stallEntryAt("s2", later, due.Add(-time.Hour), due)},
			stalled("o-1", "unclaimable"), stallSummary("unclaimable")},
		{"claim failures, a successful claim, then a timeout of the same order",
			[]store.NotificationDigestEntry{stallEntryAt("c1", run, due.Add(-4*time.Hour), due), stallEntryAt("s3", StallOccurrence("o-1", 12), due.Add(-time.Hour), due)},
			stalled("o-1", "timed_out"), stallSummary("timed_out")},
		{"an old claim-failure entry alone, the order now timed out",
			[]store.NotificationDigestEntry{stallEntryAt("c2", run, due.Add(-4*time.Hour), due)},
			stalled("o-1", "timed_out"), stallSummary("timed_out")},
		{"a continuous stall across a task state change",
			[]store.NotificationDigestEntry{stallEntryAt("s4", first, due.Add(-2*time.Hour), due)},
			stalled("o-1", "dispatch_failing"), stallSummary("dispatch_failing")},
		{"the order is no longer stalled",
			[]store.NotificationDigestEntry{stallEntryAt("s5", first, due.Add(-2*time.Hour), due), stallEntryAt("s6", later, due.Add(-time.Hour), due)},
			TaskState{Workspace: "alpha", Title: "Live title", State: core.TaskRunning, Reason: "working"}, ""},
		{"stalled now on another order",
			[]store.NotificationDigestEntry{stallEntryAt("s7", first, due.Add(-2*time.Hour), due)},
			stalled("o-2", "timed_out"), ""},
	}
	for _, c := range cases {
		f := newDigestFixture(t)
		f.st.entries = append(f.st.entries, c.entries...)
		f.entry("other", "alpha", CategoryFeedback, SubjectFeedbackReport, "rpt-1", due)
		f.open["rpt-1"] = true
		reads := 0
		f.service.Tasks = func(_ context.Context, taskID string, _ time.Time) (TaskState, error) {
			reads++
			if taskID != "t1" {
				return TaskState{}, store.ErrNotFound
			}
			return c.live, nil
		}
		if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
			t.Fatalf("%s: flush returned an error", c.label)
		}
		if len(f.delivered()) != len(c.entries)+1 {
			t.Errorf("%s: delivered %d of %d loaded entries", c.label, len(f.delivered()), len(c.entries)+1)
		}
		if reads != 1 {
			t.Errorf("%s: task reads = %d, want one per task", c.label, reads)
		}
		emails := f.q.ofKind("email_send")
		if len(emails) != 1 {
			t.Fatalf("%s: digests = %d, want 1", c.label, len(emails))
		}
		text := emails[0].args.(queue.EmailSendArgs).Text
		if strings.Contains(text, "Stored title") || strings.Contains(text, "Stored summary") {
			t.Errorf("%s: a stored stall title or summary reached the digest", c.label)
		}
		want := 0
		if c.wantSummary != "" {
			want = 1
		}
		if got := strings.Count(text, "- Live title: "); got != want {
			t.Errorf("%s: stalled lines = %d, want %d", c.label, got, want)
		}
		if c.wantSummary != "" && !strings.Contains(text, "- Live title: "+c.wantSummary) {
			t.Errorf("%s: the line does not describe the current stall", c.label)
		}
		if !strings.Contains(text, "Title other") {
			t.Errorf("%s: another entry was lost", c.label)
		}
	}
}

// The current title of a stalled task gets the cleaning a stored title got:
// an embedded line separator becomes a space, and a title that cleans to
// nothing keeps the stored one (CodeRabbit thread on digest.go:260).
func TestFlushDigestCleansTheCurrentStallTitle(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		label, live, want string
	}{
		{"a line separator in the current title", "Live title", "- Live title: "},
		{"a current title that cleans to nothing", "   ", "- Stored title s1: "},
	}
	for _, c := range cases {
		f := newDigestFixture(t)
		f.st.entries = append(f.st.entries, stallEntryAt("s1", StallOccurrence("o-1", 3), due.Add(-time.Hour), due))
		live := TaskState{Workspace: "alpha", Title: c.live, State: core.TaskRunning, Reason: ReasonStalled, OrderID: "o-1", StallReason: "timed_out"}
		f.service.Tasks = func(context.Context, string, time.Time) (TaskState, error) { return live, nil }
		if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
			t.Fatalf("%s: flush returned an error", c.label)
		}
		emails := f.q.ofKind("email_send")
		if len(emails) != 1 || !strings.Contains(emails[0].args.(queue.EmailSendArgs).Text, c.want+stallSummary("timed_out")) {
			t.Errorf("%s: the digest line does not carry the cleaned title", c.label)
		}
	}
}

// A digest reads each task row's station when it is sent, at the flush
// clock. Rows that are not about a task read nothing and show no belt. A
// failed read gives that row no belt, logs one line without the title, and
// never fails the digest. Stations change no grouping, order, or text part
// (task body item 4; invariants 9, 11, and 15).
func TestFlushDigestTaskStations(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	build := func(withStations bool) (*digestFixture, map[string]int, []time.Time, *[]string) {
		f := newDigestFixture(t)
		f.entry("e1", "alpha", CategoryApprovals, SubjectTask, "t1", due)
		f.entry("e2", "alpha", CategoryFailures, SubjectTask, "t2", due)
		f.entry("e3", "alpha", CategoryFeedback, SubjectFeedbackReport, "rpt-1", due)
		f.entry("e4", "beta", CategoryApprovals, SubjectTask, "t3", due)
		f.entry("e5", "alpha", CategoryProposals, SubjectDecision, "DEC-9", due)
		for _, subject := range []string{"t1", "t2", "rpt-1", "t3", "DEC-9"} {
			f.open[subject] = true
		}
		reads := map[string]int{}
		var clocks []time.Time
		var logs []string
		f.service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
		if withStations {
			f.service.Tasks = func(_ context.Context, taskID string, now time.Time) (TaskState, error) {
				reads[taskID]++
				clocks = append(clocks, now)
				switch taskID {
				case "t1":
					return TaskState{Title: "Secret task title", State: core.TaskRunning, column: func(context.Context) (BoardColumn, error) { return ColumnReview, nil }}, nil
				case "t2":
					return TaskState{Title: "Secret task title", State: core.TaskAwaiting, column: func(context.Context) (BoardColumn, error) { return "", errors.New("marker read failed") }}, nil
				case "t3":
					return TaskState{Title: "Secret task title", State: core.TaskAwaiting, column: func(context.Context) (BoardColumn, error) { return ColumnPlan, nil }}, nil
				}
				return TaskState{}, errors.New("unexpected task read")
			}
		}
		if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
			t.Fatalf("flush returned an error")
		}
		return f, reads, clocks, &logs
	}
	plain, _, _, _ := build(false)
	f, reads, clocks, logs := build(true)
	emails, plainEmails := f.q.ofKind("email_send"), plain.q.ofKind("email_send")
	if len(emails) != 1 || len(plainEmails) != 1 {
		t.Fatalf("digests = %d, want 1: a station read failure must not stop the digest", len(emails))
	}
	args, plainArgs := emails[0].args.(queue.EmailSendArgs), plainEmails[0].args.(queue.EmailSendArgs)
	if args.Text != plainArgs.Text || args.Subject != plainArgs.Subject {
		t.Fatalf("stations changed the text part or the subject")
	}
	if reads["t1"] != 1 || reads["t2"] != 1 || reads["t3"] != 1 || len(reads) != 3 {
		t.Fatalf("task reads = %v, want one per task row and none for other rows", reads)
	}
	for _, clock := range clocks {
		if !clock.Equal(testNow) {
			t.Fatalf("a station was read at %s, want the flush clock", clock)
		}
	}
	if strings.Count(args.HTML, "width: 18px; height: 8px;") != 2 || !strings.Contains(args.HTML, `font-weight: 700; color: #96590c;">Review</td>`) || !strings.Contains(args.HTML, `font-weight: 700; color: #96590c;">Plan</td>`) {
		t.Fatalf("the digest does not show one small belt on each task row whose station read")
	}
	if len(*logs) != 1 || strings.Contains((*logs)[0], "Secret task title") || !strings.Contains((*logs)[0], "station") {
		t.Fatalf("log lines = %d, want one station line without the title", len(*logs))
	}
	// Order is unchanged: workspace, then category display order.
	html := args.HTML
	order := []string{"Title e1", "Title e2", "Title e5", "Title e3", "Title e4"}
	last := -1
	for _, title := range order {
		at := strings.Index(html, title)
		if at < last {
			t.Fatalf("the digest order changed at %s", title)
		}
		last = at
	}
}

// TestFlushDigestKeepsForumEntriesLast proves that a forum entry is
// informational: the flush never asks whether its subject is still open, the
// email groups it last in its workspace under the Forum label with the
// thread link, and its row shows no station (component-operator-notifications
// v5 invariants 9 and 15; DEC-171(6)).
func TestFlushDigestKeepsForumEntriesLast(t *testing.T) {
	f := newDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f.entry("forum", "alpha", CategoryForum, SubjectForumThread, "fth-1", due)
	f.entry("done", "alpha", CategoryCompletions, SubjectTask, "t9", due)
	f.st.entries[0].TargetPath = ForumThreadPath("alpha", "fth-1")
	asked := 0
	f.service.Subjects = func(context.Context, store.NotificationDigestEntry) (SubjectStatus, error) {
		asked++
		return SubjectStatus{}, nil
	}
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	if asked != 0 {
		t.Fatalf("the flush asked %d times whether an informational entry is open", asked)
	}
	jobs := f.q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("digest emails = %d, want 1", len(jobs))
	}
	email := jobs[0].args.(queue.EmailSendArgs)
	completions, forum := strings.Index(email.Text, "Completions"), strings.Index(email.Text, "Forum")
	if completions < 0 || forum < completions || !strings.Contains(email.Text, "Title forum") {
		t.Fatal("the forum group is missing or not last")
	}
	if !strings.Contains(email.Text, "https://conveyor.example.test/w/alpha/forum/fth-1") {
		t.Fatal("the forum row lacks the thread link")
	}
	if strings.Count(email.HTML, `class="cv-tone-forum"`) == 0 {
		t.Fatal("the forum group has no Forum tone")
	}
}

// reportReader is a SubjectReader that answers feedback reports from a map,
// counts each read, and answers a fixed error for the IDs in errs.
type reportReader struct {
	subjectReader
	mu      sync.Mutex
	reports map[string]store.FeedbackReport
	details store.FeedbackReportDetails
	errs    map[string]error
	reads   map[string]int
}

func (r *reportReader) ReadFeedbackReport(_ context.Context, id string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reads == nil {
		r.reads = map[string]int{}
	}
	r.reads[id]++
	if err := r.errs[id]; err != nil {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, err
	}
	report, ok := r.reports[id]
	if !ok {
		return store.FeedbackReport{}, store.FeedbackReportDetails{}, store.ErrNotFound
	}
	return report, r.details, nil
}

// feedbackDigestFixture is a digest fixture whose subject check reads
// feedback reports through StoreSubjects, with one environment, "Runtime
// production", and one reply link of crate "Replies".
func feedbackDigestFixture(t *testing.T) (*digestFixture, *reportReader, *[]string) {
	t.Helper()
	f := newDigestFixture(t)
	reader := &reportReader{reports: map[string]store.FeedbackReport{}, details: store.FeedbackReportDetails{
		Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: "Runtime production"}},
		Replies:      map[string]store.FeedbackReportReply{"rl-1": {LinkID: "rl-1", CrateID: "cr-1", CrateName: "Replies"}},
	}}
	f.service.Subjects = StoreSubjects(reader, nil, nil)
	var logs []string
	f.service.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	return f, reader, &logs
}

// feedbackEntry is a stored feedback entry with the fixed copy that the
// base commit recorded.
func (f *digestFixture) feedbackEntry(id, reportID string, due time.Time) {
	f.entry(id, "alpha", CategoryFeedback, SubjectFeedbackReport, reportID, due)
	last := &f.st.entries[len(f.st.entries)-1]
	last.Title, last.Summary, last.TargetPath = "New feedback report", "A new feedback report is in the Inbox.", InboxPath("alpha", "", reportID)
}

// TestFlushDigestNamesFeedbackRows proves the digest rows of the task's
// first paragraph: each row shows the report's summary and, under it, the
// line with the count the report holds at the flush, from the one read that
// also decides that the report is open. A row recorded with the fixed copy
// gets the current copy, a reply message names its crate, and a closed
// report is left out (component-operator-notifications v6 invariants 9 and
// 20).
func TestFlushDigestNamesFeedbackRows(t *testing.T) {
	f, reader, logs := feedbackDigestFixture(t)
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	reader.reports["rpt-auth"] = testWatcherReport("rpt-auth", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1)
	// The edge report was created with a count of 1 and seen again before
	// the flush.
	reader.reports["rpt-edge"] = testWatcherReport("rpt-edge", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 2)
	reader.reports["rpt-reply"] = testReplyReport("rpt-reply", store.ReplyMessageRequest, "Please add a CSV export.")
	closed := testWatcherReport("rpt-closed", store.FeedbackReportError, "Closed already", "", 5)
	closed.State = store.FeedbackReportClosed
	reader.reports["rpt-closed"] = closed
	f.feedbackEntry("e1", "rpt-auth", due)
	f.feedbackEntry("e2", "rpt-edge", due)
	f.st.entries[1].Title, f.st.entries[1].Summary = "A pre-stop hook failed on a pod of edge.", "Alert in Runtime production, service edge. Seen 1 time."
	f.feedbackEntry("e3", "rpt-reply", due)
	f.feedbackEntry("e4", "rpt-closed", due)
	if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
		t.Fatalf("flush returned an error")
	}
	jobs := f.q.ofKind("email_send")
	if len(jobs) != 1 {
		t.Fatalf("digest emails = %d, want 1", len(jobs))
	}
	email := jobs[0].args.(queue.EmailSendArgs)
	wantRows := "\nFeedback\n" +
		"- A pre-stop hook failed on a pod of auth-api.: Alert in Runtime production, service auth-api. Seen 1 time.\n  https://conveyor.example.test/w/alpha/inbox?selected=rpt-auth\n" +
		"- A pre-stop hook failed on a pod of edge.: Alert in Runtime production, service edge. Seen 2 times.\n  https://conveyor.example.test/w/alpha/inbox?selected=rpt-edge\n" +
		"- Please add a CSV export.: Request from a reply link for crate Replies.\n  https://conveyor.example.test/w/alpha/inbox?selected=rpt-reply\n"
	if email.Subject != "Conveyor digest: 3 items" || !strings.Contains(email.Text, wantRows) || strings.Contains(email.Text, "Closed already") || strings.Contains(email.Text, "New feedback report") {
		t.Fatalf("digest text:\n%s\nwant the rows:\n%s", email.Text, wantRows)
	}
	for _, want := range []string{
		`>A pre-stop hook failed on a pod of auth-api.</a></div>` + "\n" + `<div class="cv-muted" style="font-size: 13px; line-height: 20px; color: #5e636e;">Alert in Runtime production, service auth-api. Seen 1 time.</div>`,
		`>A pre-stop hook failed on a pod of edge.</a></div>` + "\n" + `<div class="cv-muted" style="font-size: 13px; line-height: 20px; color: #5e636e;">Alert in Runtime production, service edge. Seen 2 times.</div>`,
	} {
		if !strings.Contains(email.HTML, want) {
			t.Fatalf("digest HTML lacks the row %q", want)
		}
	}
	if strings.Count(email.HTML, `colspan="2"`) != 3 || strings.Contains(email.HTML, `width="112"`) {
		t.Fatalf("a feedback row does not use the whole width")
	}
	for id, n := range reader.reads {
		if n != 1 {
			t.Fatalf("report %s was read %d times, want once", id, n)
		}
	}
	if len(reader.reads) != 4 || len(f.delivered()) != 4 || len(*logs) != 0 {
		t.Fatalf("reads=%d delivered=%d logs=%q", len(reader.reads), len(f.delivered()), *logs)
	}
}

// TestFlushDigestFeedbackFailures proves each flush failure. A report the
// read does not find is left out, and any other read error fails the job
// before it marks an entry, as at the base commit (operator answer 1 on the
// plan). An open report whose environment or crate name is missing or blank
// gets the fixed copy and one log line that holds IDs only.
func TestFlushDigestFeedbackFailures(t *testing.T) {
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	t.Run("a report the read does not find is left out", func(t *testing.T) {
		f, reader, _ := feedbackDigestFixture(t)
		reader.reports["rpt-auth"] = testWatcherReport("rpt-auth", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1)
		f.feedbackEntry("e1", "rpt-gone", due)
		f.feedbackEntry("e2", "rpt-auth", due)
		if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
			t.Fatalf("flush returned an error")
		}
		email := f.q.ofKind("email_send")[0].args.(queue.EmailSendArgs)
		if email.Subject != "Conveyor digest: 1 item" || strings.Contains(email.Text, "rpt-gone") || len(f.delivered()) != 2 {
			t.Fatalf("a missing report was not left out")
		}
		f2, _, _ := feedbackDigestFixture(t)
		f2.feedbackEntry("e1", "rpt-gone", due)
		if err := f2.service.FlushDigest(t.Context(), "alpha", f2.args("alpha")); err != nil || len(f2.q.ofKind("email_send")) != 0 || len(f2.delivered()) != 1 {
			t.Fatalf("a digest of only a missing report was sent or not marked")
		}
	})
	t.Run("any other read error fails the job before marking", func(t *testing.T) {
		f, reader, logs := feedbackDigestFixture(t)
		reader.reports["rpt-auth"] = testWatcherReport("rpt-auth", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1)
		reader.errs = map[string]error{"rpt-auth": errors.New("connection reset: A pre-stop hook failed")}
		f.feedbackEntry("e1", "rpt-auth", due)
		err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha"))
		if !errors.Is(err, errDigestRead) || len(f.delivered()) != 0 || len(f.q.ofKind("email_send")) != 0 {
			t.Fatalf("a failed read did not fail the job before marking (err=%v delivered=%d)", err, len(f.delivered()))
		}
		for _, line := range *logs {
			if strings.Contains(line, "pre-stop") {
				t.Fatalf("a log line holds report text: %q", line)
			}
		}
	})
	t.Run("a missing name gives the fixed copy", func(t *testing.T) {
		f, reader, logs := feedbackDigestFixture(t)
		reader.details.Environments = map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: " \n "}}
		reader.details.Replies = map[string]store.FeedbackReportReply{}
		reader.reports["rpt-auth"] = testWatcherReport("rpt-auth", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1)
		reader.reports["rpt-reply"] = testReplyReport("rpt-reply", store.ReplyMessageProblem, "The export button does nothing.")
		f.feedbackEntry("e1", "rpt-auth", due)
		f.feedbackEntry("e2", "rpt-reply", due)
		f.st.entries[1].Title, f.st.entries[1].Summary = "The export button does nothing.", "Problem from a reply link for crate Old name."
		if err := f.service.FlushDigest(t.Context(), "alpha", f.args("alpha")); err != nil {
			t.Fatalf("flush returned an error")
		}
		email := f.q.ofKind("email_send")[0].args.(queue.EmailSendArgs)
		want := "- New feedback report: A new feedback report is in the Inbox.\n  https://conveyor.example.test/w/alpha/inbox?selected=rpt-auth\n- New message: A new message from a reply link is in the Inbox.\n  https://conveyor.example.test/w/alpha/inbox?selected=rpt-reply\n"
		if !strings.Contains(email.Text, want) || strings.Contains(email.Text, "pre-stop") || strings.Contains(email.Text, "export button") {
			t.Fatalf("digest text:\n%s\nwant the fixed rows", email.Text)
		}
		wantLogs := []string{
			"Feedback email uses fixed text. workspace=alpha environment_id=env-1 report_id=rpt-auth outcome=read_failed field=environment_name",
			"Feedback email uses fixed text. workspace=alpha environment_id= report_id=rpt-reply outcome=read_failed field=crate_name",
		}
		if !slices.Equal(*logs, wantLogs) {
			t.Fatalf("logs = %q, want %q", *logs, wantLogs)
		}
	})
}
