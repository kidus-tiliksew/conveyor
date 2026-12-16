package httpapi

// REST writers notify after their write returns, through the requester-free
// recipients read on the volatile backend (component-operator-notifications,
// Category mapping, invariants 5, 11, 13, and 14). A report ingest notifies
// each report it created and no report it updated; a reply-link message
// notifies by its report ID; a decision and a requirement proposal notify
// the people who confirm documents, never the person who proposed it.
// Failure messages print fixed labels and counts.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type hookJob struct {
	kind, key string
	args      any
}

type hookRecorder struct {
	mu   sync.Mutex
	jobs []hookJob
}

func (r *hookRecorder) enqueue(_ context.Context, _, kind, key string, args any, _ int, _, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = append(r.jobs, hookJob{kind: kind, key: key, args: args})
	return true, nil
}

func (r *hookRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

// ofKind returns the number of recorded jobs of one kind.
func (r *hookRecorder) ofKind(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, job := range r.jobs {
		if job.kind == kind {
			n++
		}
	}
	return n
}

// emails returns the recorded email jobs.
func (r *hookRecorder) emails() []queue.EmailSendArgs {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []queue.EmailSendArgs
	for _, job := range r.jobs {
		if email, ok := job.args.(queue.EmailSendArgs); ok {
			out = append(out, email)
		}
	}
	return out
}

// hookLog keeps the notifier's log lines.
type hookLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *hookLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *hookLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// feedbackLines returns the log lines of feedback emails that use the fixed
// text.
func (l *hookLog) feedbackLines() []string {
	var out []string
	for _, line := range l.all() {
		if strings.HasPrefix(line, "Feedback email uses fixed text.") {
			out = append(out, line)
		}
	}
	return out
}

// hookReadCounter counts the report and crate name reads that the feedback
// hooks make through the server's store, and can fail or trim the batch read.
type hookReadCounter struct {
	store.Backend
	mu         sync.Mutex
	batchReads int
	batchIDs   int
	oneReads   int
	nameReads  int
	batchErr   error
	omit       map[string]bool
	blankNames bool
	// onRead, when set, sees the IDs of the first batch read before it is
	// answered, so a case can choose which report the read leaves out.
	onRead func(ids []string)
}

func (c *hookReadCounter) ReadFeedbackReports(ctx context.Context, ids []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	c.mu.Lock()
	onRead := c.onRead
	c.onRead = nil
	c.mu.Unlock()
	if onRead != nil {
		onRead(slices.Clone(ids))
	}
	c.mu.Lock()
	c.batchReads++
	c.batchIDs += len(ids)
	fail, omit, blank := c.batchErr, c.omit, c.blankNames
	c.mu.Unlock()
	if fail != nil {
		return nil, store.FeedbackReportDetails{}, fail
	}
	reports, details, err := c.Backend.ReadFeedbackReports(ctx, ids)
	var kept []store.FeedbackReport
	for _, report := range reports {
		if !omit[report.ID] {
			kept = append(kept, report)
		}
	}
	if blank {
		for id, environment := range details.Environments {
			environment.Name = " \n "
			details.Environments[id] = environment
		}
	}
	return kept, details, err
}

func (c *hookReadCounter) ReadFeedbackReport(ctx context.Context, id string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	c.mu.Lock()
	c.oneReads++
	c.mu.Unlock()
	return c.Backend.ReadFeedbackReport(ctx, id)
}

func (c *hookReadCounter) GetFeedbackReport(ctx context.Context, id string) (store.FeedbackReport, error) {
	c.mu.Lock()
	c.oneReads++
	c.mu.Unlock()
	return c.Backend.GetFeedbackReport(ctx, id)
}

func (c *hookReadCounter) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	c.mu.Lock()
	c.nameReads++
	c.mu.Unlock()
	return c.Backend.CrateNames(ctx, ids)
}

// reads returns the batch report reads, the IDs they named, the single
// report reads, and the crate name reads.
func (c *hookReadCounter) reads() (batch, ids, one, names int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.batchReads, c.batchIDs, c.oneReads, c.nameReads
}

// hookOperator is the workspace operator, the member the manager token
// names.
func hookOperator(t *testing.T, h *environmentHarness) string {
	t.Helper()
	operator, err := h.st.VerifyPersonalAccessToken(h.ctx, h.manager())
	if err != nil {
		t.Fatal("token read failed")
	}
	return operator.ID
}

// feedbackImmediate saves preferences that send the feedback category to
// one person at once; every other category goes to the digest.
func feedbackImmediate(t *testing.T, h *environmentHarness, userID string) {
	t.Helper()
	modes := map[string]string{}
	for _, category := range notifications.Categories {
		modes[category] = notifications.ModeDigest
	}
	modes[notifications.CategoryFeedback] = notifications.ModeImmediate
	prefs := store.NotificationPreferences{Categories: modes, DefaultTaskScope: notifications.ScopeAll, DigestCadence: notifications.CadenceDaily, DigestUTCHour: 9}
	if _, err := h.st.PutNotificationPreferences(h.ctx, userID, 0, prefs); err != nil {
		t.Fatalf("preference write failed: %v", err)
	}
}

// hookWorkspaceName is the workspace name an email states.
func hookWorkspaceName(t *testing.T, h *environmentHarness) string {
	t.Helper()
	workspace, err := h.st.GetWorkspace(h.ctx, "alpha")
	if err != nil || workspace.Name == "" {
		t.Fatal("workspace read failed")
	}
	return workspace.Name
}

// hookSecret is a credential shape the store's redaction removes.
const hookSecret = "ghp_0123456789abcdefghij0123456789abcdefghij"

// requireNoText fails when any value holds one of the texts.
func requireNoText(t *testing.T, what string, values []string, texts ...string) {
	t.Helper()
	for _, value := range values {
		for _, text := range texts {
			if text != "" && strings.Contains(value, text) {
				t.Fatalf("%s holds %q: %q", what, text, value)
			}
		}
	}
}

func hookNotifier(st store.Backend) (*notifications.Router, *hookRecorder) {
	recorder := &hookRecorder{}
	now := func() time.Time { return time.Now().UTC() }
	return &notifications.Router{
		Store: st, Identities: st, MailEnabled: true, PublicURL: "https://conveyor.example.test",
		Enqueue: recorder.enqueue, Tasks: notifications.StoreTaskStates(st, nil), Now: now,
		Logf: func(string, ...any) {},
	}, recorder
}

// pendingDigestEntries returns every pending digest entry of the members of
// alpha, keyed by user ID.
func pendingDigestEntries(t *testing.T, st store.Backend, ctx context.Context) map[string][]store.NotificationDigestEntry {
	t.Helper()
	members, err := st.ListNotificationRecipients(ctx, "alpha")
	if err != nil {
		t.Fatal("recipient read failed")
	}
	out := map[string][]store.NotificationDigestEntry{}
	for _, member := range members {
		entries, err := st.ListDueNotificationDigestEntries(ctx, member.UserID, time.Now().Add(48*time.Hour))
		if err != nil {
			t.Fatal("digest read failed")
		}
		out[member.UserID] = entries
	}
	return out
}

func entriesWith(entries map[string][]store.NotificationDigestEntry, part string) int {
	n := 0
	for _, list := range entries {
		for _, entry := range list {
			if strings.Contains(entry.SourceEventKey, part) {
				n++
			}
		}
	}
	return n
}

// TestNotificationHookReportIngestNotifiesCreatedReportsOnly proves that a
// report request notifies each report it created and no report it updated,
// and that each entry and email names the report with the stored, redacted
// summary: the text as it arrived and the secret in it never reach a title,
// a summary, a subject line, or a log line (component-operator-notifications
// v6 invariant 20; component-feedback-reports invariant 5).
func TestNotificationHookReportIngestNotifiesCreatedReportsOnly(t *testing.T) {
	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	logs := &hookLog{}
	notifier.Logf = logs.logf
	h.server.Notifier = notifier
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
	workspace := hookWorkspaceName(t, h.environmentHarness)
	arrived := "Request failed with token " + hookSecret
	h.acceptReport(reportBody(`"kind":"error","key":"hook-first","summary":"` + arrived + `"`))
	waitFeedbackNotifications(t, h.server)
	report := h.reportByKey("hook-first")
	if report.Summary == arrived || strings.Contains(report.Summary, hookSecret) || !strings.Contains(report.Summary, "[REDACTED:") {
		t.Fatalf("the stored summary %q is not the redacted text", report.Summary)
	}
	entries := pendingDigestEntries(t, h.st, h.ctx)
	created := entriesWith(entries, ":feedback_report:"+report.ID)
	if created == 0 || created != recorder.ofKind("notification_digest") || recorder.ofKind("email_send") != 1 {
		t.Fatalf("feedback digest entries = %d, digest jobs = %d, emails = %d, want one entry per digest operator and one email",
			created, recorder.ofKind("notification_digest"), recorder.ofKind("email_send"))
	}
	// A second request for the same key updates the report: nothing new.
	h.acceptReport(reportBody(`"kind":"error","key":"hook-first","summary":"` + arrived + `"`))
	waitFeedbackNotifications(t, h.server)
	if again := entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:"); again != created || recorder.count() != created+1 {
		t.Fatalf("an updated report notified again (%d entries)", again)
	}
	// A request with an update and a new report notifies only the new one.
	h.acceptReport(reportBody(`"kind":"error","key":"hook-first","summary":"`+arrived+`"`, reportEntryJSON("hook-second", `"service":"checkout"`)))
	waitFeedbackNotifications(t, h.server)
	second := h.reportByKey("hook-second")
	after := pendingDigestEntries(t, h.st, h.ctx)
	if entriesWith(after, ":feedback_report:"+second.ID) != created || entriesWith(after, ":feedback_report:") != 2*created || recorder.ofKind("email_send") != 2 {
		t.Fatalf("a mixed request did not notify exactly its new report")
	}
	want := map[string][2]string{
		report.ID: {report.Summary, "Error in Production. Seen 1 time."},
		second.ID: {"Request failed", "Error in Production, service checkout. Seen 1 time."},
	}
	var shown []string
	for _, list := range after {
		for _, entry := range list {
			pair, ok := want[entry.SubjectID]
			if !ok || entry.Title != pair[0] || entry.Summary != pair[1] {
				t.Fatalf("entry of %s reads %q / %q, want %q", entry.SubjectID, entry.Title, entry.Summary, pair)
			}
			shown = append(shown, entry.Title, entry.Summary, entry.SourceEventKey, entry.TargetPath)
		}
	}
	emails := recorder.emails()
	wantSubjects := []string{"New error in Production: " + report.Summary + " (" + workspace + ")", "New error in Production: Request failed (" + workspace + ")"}
	for i, email := range emails {
		if email.Subject != wantSubjects[i] {
			t.Fatalf("email %d subject = %q, want %q", i, email.Subject, wantSubjects[i])
		}
		shown = append(shown, email.Subject)
	}
	requireNoText(t, "a title, summary, or subject line", shown, arrived, hookSecret)
	requireNoText(t, "a log line", logs.all(), arrived, hookSecret, report.Summary)
}

func TestNotificationHookProposalsSuppressTheProposer(t *testing.T) {
	h := newEnvironmentHarness(t)
	notifier, _ := hookNotifier(h.st)
	h.server.Notifier = notifier
	operator, err := h.st.VerifyPersonalAccessToken(h.ctx, h.manager())
	if err != nil {
		t.Fatal("token read failed")
	}
	// A maintainer proposes a decision: the operator, who confirms
	// documents, gets it in the digest by the unsaved default.
	maintainer := h.tokens[core.WorkspaceRoleMaintainer]
	if response := h.do(maintainer, http.MethodPost, "/v1/decisions", `{"statement":"Keep one queue.","context":"Two queues drift.","alternatives_rejected":"Two queues."}`); response.Code != http.StatusCreated {
		t.Fatalf("decision status=%d", response.Code)
	}
	// The operator proposes a requirement: the operator is the actor and
	// gets nothing.
	if response := h.do(h.manager(), http.MethodPost, "/v1/requirements", `{"id":"req-hook","title":"Hook requirement","content":"# Hook\n\n`+"```conveyor:requirements\\n- id: REQ-1\\n  statement: A proposal notifies.\\n```"+`"}`); response.Code != http.StatusCreated {
		t.Fatalf("requirement status=%d", response.Code)
	}
	entries := pendingDigestEntries(t, h.st, h.ctx)
	mine := map[string][]store.NotificationDigestEntry{operator.ID: entries[operator.ID]}
	if entriesWith(mine, ":decision:DEC-") != 1 || entriesWith(mine, ":requirement:req-hook:v1") != 0 {
		t.Fatalf("operator proposal entries: decisions=%d requirements=%d, want 1 and 0", entriesWith(mine, ":decision:DEC-"), entriesWith(mine, ":requirement:req-hook:v1"))
	}
	members, _ := h.st.ListNotificationRecipients(h.ctx, "alpha")
	for _, member := range members {
		if member.UserID == operator.ID {
			continue
		}
		if got := len(entries[member.UserID]); got != 0 {
			t.Errorf("role %s without confirm_documents got %d proposal entries", member.Role, got)
		}
	}
	for _, entry := range entries[operator.ID] {
		if entry.TargetPath != "/w/alpha/inbox?band=decisions&selected=decision%3ADEC-1" || entry.Category != notifications.CategoryProposals {
			t.Fatalf("decision entry does not link to its Inbox row")
		}
	}
}

// TestNotificationHookReplyLinkMessage proves that a reply-link message
// notifies by its report ID and names the message with the stored, redacted
// summary and the crate's name. The text as it arrived, the secret in it,
// and the reply link's secret never reach a title, a summary, a subject
// line, or a log line, and the subject line holds no text of the message
// (component-operator-notifications v6 invariant 20;
// component-feedback-reports invariant 35).
func TestNotificationHookReplyLinkMessage(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	notifier, recorder := hookNotifier(h.st)
	logs := &hookLog{}
	notifier.Logf = logs.logf
	h.server.Notifier = notifier
	feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
	workspace := hookWorkspaceName(t, h.environmentHarness)
	arrived := "The checkout page shows an error.\nMy token is " + hookSecret
	requireReplyStatus(t, "message", h.send(h.link.Value, "", arrived), http.StatusAccepted)
	waitFeedbackNotifications(t, h.server)
	stored := h.stored()
	if len(stored) != 1 {
		t.Fatalf("stored messages = %d, want 1", len(stored))
	}
	summary, _ := stored[0]["summary"].(string)
	if summary == "" || strings.Contains(summary, hookSecret) || !strings.Contains(summary, "[REDACTED:") {
		t.Fatalf("the stored summary %q is not the redacted text", summary)
	}
	wantTitle := "The checkout page shows an error. My token is " + summary[strings.Index(summary, "[REDACTED:"):]
	entries := pendingDigestEntries(t, h.st, h.ctx)
	if got := entriesWith(entries, ":feedback_report:rpt-"); got == 0 {
		t.Fatal("a reply-link message notified nobody")
	}
	var shown []string
	for _, list := range entries {
		for _, entry := range list {
			if entry.Title != wantTitle || entry.Summary != "Problem from a reply link for crate Replies." {
				t.Fatalf("entry reads %q / %q, want %q / the reply line", entry.Title, entry.Summary, wantTitle)
			}
			shown = append(shown, entry.Title, entry.Summary, entry.SourceEventKey, entry.TargetPath)
		}
	}
	emails := recorder.emails()
	if len(emails) != 1 || emails[0].Subject != "New message from a reply link ("+workspace+")" {
		t.Fatalf("emails = %d, want one with the fixed reply subject line", len(emails))
	}
	requireNoText(t, "the subject line", []string{emails[0].Subject}, "checkout", "token", "REDACTED")
	shown = append(shown, emails[0].Subject)
	requireNoText(t, "a title, summary, or subject line", shown, arrived, hookSecret, h.link.Value)
	requireNoText(t, "a log line", logs.all(), arrived, hookSecret, h.link.Value, "checkout page")
}

// TestNotificationHookDisabledMailReadsNothing proves that with mail
// disabled neither route reads a report or a crate name for a notification
// (component-operator-notifications invariant 11).
func TestNotificationHookDisabledMailReadsNothing(t *testing.T) {
	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	notifier.MailEnabled = false
	counter := &hookReadCounter{Backend: h.st}
	h.server.Store = counter
	h.server.Notifier = notifier
	h.acceptReport(reportBody(reportEntryJSON("quiet")))
	if recorder.count() != 0 || entriesWith(pendingDigestEntries(t, h.st, h.ctx), ":feedback_report:") != 0 {
		t.Fatal("disabled mail recorded a notification")
	}
	if batch, _, _, names := counter.reads(); batch != 0 || names != 0 {
		t.Fatalf("disabled mail made %d report reads and %d name reads on the report route", batch, names)
	}

	reply := newReplyPublicHarness(t, 0, roomy)
	replyNotifier, replyRecorder := hookNotifier(reply.st)
	replyNotifier.MailEnabled = false
	replyCounter := &hookReadCounter{Backend: reply.double}
	reply.server.Store = replyCounter
	reply.server.Notifier = replyNotifier
	requireReplyStatus(t, "message", reply.send(reply.link.Value, "", "Quiet message."), http.StatusAccepted)
	if replyRecorder.count() != 0 || entriesWith(pendingDigestEntries(t, reply.st, reply.ctx), ":feedback_report:") != 0 {
		t.Fatal("disabled mail recorded a reply notification")
	}
	if batch, _, one, names := replyCounter.reads(); batch != 0 || one != 0 || names != 0 {
		t.Fatalf("disabled mail made %d batch reads, %d report reads, and %d name reads on the reply route", batch, one, names)
	}
}

// hookPreviewOpen opens the hidden preview element of both HTML emails.
const hookPreviewOpen = `<div style="display: none; max-height: 0; overflow: hidden; opacity: 0; color: transparent;">`

// requireFeedbackEmail checks every part of an immediate feedback email
// against the exact copy: the subject line, the title and the line under
// it in the HTML part, the hidden preview text, and the plain-text part.
func requireFeedbackEmail(t *testing.T, what string, email queue.EmailSendArgs, subject, title, line string) {
	t.Helper()
	if email.Subject != subject {
		t.Fatalf("%s: subject = %q, want %q", what, email.Subject, subject)
	}
	escTitle, escLine := template.HTMLEscapeString(title), template.HTMLEscapeString(line)
	if !strings.Contains(email.HTML, hookPreviewOpen+escTitle+" "+escLine+"\u200c") {
		t.Fatalf("%s: the preview text is not the title and the line", what)
	}
	if !strings.Contains(email.HTML, `color: #1d1f24;">`+escTitle+`</h1>`) || !strings.Contains(email.HTML, `color: #33363d;">`+escLine+`</div>`) {
		t.Fatalf("%s: the HTML part does not show the title and then the line", what)
	}
	if !strings.HasPrefix(email.Text, title+"\n"+line+"\n\nWorkspace: ") {
		t.Fatalf("%s: the text part starts %q", what, email.Text[:min(len(email.Text), 200)])
	}
}

// TestNotificationHookFeedbackEmailsRedactAtEachRoute sends a summary that
// holds a credential the store redacts, through each route, and proves that
// the subject line, the title, the line, the preview text, the plain-text
// part, and the HTML part of the immediate email hold the store's
// placeholder and never the credential. The digest row at the flush does
// the same, with the count the report holds at the flush
// (component-operator-notifications v6 invariant 20;
// component-feedback-reports invariants 5 and 35). The report route reads
// the created reports once, and the reply route reads the crate's name once
// and the report never again.
func TestNotificationHookFeedbackEmailsRedactAtEachRoute(t *testing.T) {
	type routed struct {
		h       *environmentHarness
		counter *hookReadCounter
		send    func()
		again   func()
		subject func(title string) string
		line    string
		lineAt  string
		raw     string
		extra   []string
	}
	for _, route := range []string{"report", "reply"} {
		var r routed
		switch route {
		case "report":
			h := newFeedbackHarness(t)
			r.h = h.environmentHarness
			r.counter = &hookReadCounter{Backend: h.st}
			h.server.Store = r.counter
			r.raw = "Login failed for token " + hookSecret
			body := reportBody(`"kind":"alert","key":"leak","service":"auth-api","summary":` + strconv.Quote(r.raw))
			r.send = func() { h.acceptReport(body) }
			r.again = func() { h.acceptReport(body) }
			r.line, r.lineAt = "Alert in Production, service auth-api. Seen 1 time.", "Alert in Production, service auth-api. Seen 2 times."
			r.subject = func(title string) string {
				return "New alert in Production: " + title + " (" + hookWorkspaceName(t, r.h) + ")"
			}
		case "reply":
			h := newReplyPublicHarness(t, 0, roomy)
			r.h = h.environmentHarness
			r.counter = &hookReadCounter{Backend: h.double}
			h.server.Store = r.counter
			r.raw = "Login failed for token " + hookSecret
			r.send = func() {
				requireReplyStatus(t, "message", h.post("/v1/reply/messages", replyMessageBody(h.link.Value, store.ReplyMessageRequest, r.raw), "", nil), http.StatusAccepted)
			}
			r.line, r.lineAt = "Request from a reply link for crate Replies.", "Request from a reply link for crate Replies."
			r.subject = func(string) string { return "New message from a reply link (" + hookWorkspaceName(t, r.h) + ")" }
			r.extra = []string{h.link.Value}
		}
		notifier, recorder := hookNotifier(r.h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		r.h.server.Notifier = notifier
		feedbackImmediate(t, r.h, hookOperator(t, r.h))
		r.send()
		waitFeedbackNotifications(t, r.h.server)
		if batch, ids, one, names := r.counter.reads(); (route == "report" && (batch != 1 || ids != 1 || names != 0)) || (route == "reply" && (batch != 0 || one != 0 || names != 1)) {
			t.Fatalf("%s: batch reads=%d ids=%d single reads=%d name reads=%d", route, batch, ids, one, names)
		}
		emails := recorder.emails()
		if len(emails) != 1 {
			t.Fatalf("%s: emails = %d, want 1", route, len(emails))
		}
		var title string
		for _, list := range pendingDigestEntries(t, r.h.st, r.h.ctx) {
			for _, entry := range list {
				title = entry.Title
			}
		}
		if !strings.Contains(title, "[REDACTED:") || strings.Contains(title, hookSecret) {
			t.Fatalf("%s: the title %q is not the store's redacted summary", route, title)
		}
		requireFeedbackEmail(t, route+" immediate", emails[0], r.subject(title), title, r.line)
		requireNoText(t, route+" immediate email", []string{emails[0].Subject, emails[0].Text, emails[0].HTML}, hookSecret, r.raw)

		// The digest row at the flush reads the report once and states the
		// count it holds then.
		if r.again != nil {
			r.again()
			waitFeedbackNotifications(t, r.h.server)
		}
		var digestUser string
		for user, list := range pendingDigestEntries(t, r.h.st, r.h.ctx) {
			if len(list) > 0 {
				digestUser = user
			}
		}
		if digestUser == "" {
			t.Fatalf("%s: no person has the report in a digest", route)
		}
		notifier.Subjects = notifications.StoreSubjects(r.counter, nil, nil)
		notifier.Now = func() time.Time { return time.Now().UTC().Add(72 * time.Hour) }
		_, _, before, _ := r.counter.reads()
		if err := notifier.FlushDigest(r.h.ctx, "alpha", queue.NotificationDigestArgs{WorkspaceID: "alpha", UserID: digestUser, WindowKey: "test"}); err != nil {
			t.Fatalf("%s: flush failed: %v", route, err)
		}
		if _, _, after, _ := r.counter.reads(); after != before+1 {
			t.Fatalf("%s: the flush made %d report reads for one row, want 1", route, after-before)
		}
		emails = recorder.emails()
		digest := emails[len(emails)-1]
		if digest.Subject != "Conveyor digest: 1 item" || !strings.Contains(digest.Text, "\n- "+title+": "+r.lineAt+"\n") {
			t.Fatalf("%s: the digest text does not hold the row %q / %q:\n%s", route, title, r.lineAt, digest.Text)
		}
		if !strings.Contains(digest.HTML, ">"+template.HTMLEscapeString(title)+"</a>") || !strings.Contains(digest.HTML, `color: #5e636e;">`+template.HTMLEscapeString(r.lineAt)+"</div>") {
			t.Fatalf("%s: the digest HTML does not show the row", route)
		}
		requireNoText(t, route+" digest email", []string{digest.Subject, digest.Text, digest.HTML}, hookSecret, r.raw)
		requireNoText(t, route+" log line", logs.all(), append([]string{hookSecret, r.raw, title}, r.extra...)...)
	}
}

// hookOrder records, in order, what a route does before its notification
// hook's first read: the store write's return, the response status and body
// the handler wrote, and each flush. At the first notification read it keeps
// a copy of what had happened, so a test can prove that the route answered
// before any notification work began.
type hookOrder struct {
	mu           sync.Mutex
	events       []string
	status       int
	body         bytes.Buffer
	flushes      int
	atRead       *hookOrderSnapshot
	readSeen     int
	observeState func() limiterStateSnapshot
	atWrite      *limiterStateSnapshot
	atFirstRead  *limiterStateSnapshot
}

// hookOrderSnapshot is what had happened when the first notification read
// began.
type hookOrderSnapshot struct {
	events  []string
	status  int
	body    string
	flushes int
}

func (o *hookOrder) add(event string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
}

// notificationRead records a notification read and, at the first one, keeps
// what had happened before it.
func (o *hookOrder) notificationRead(name string) {
	var state *limiterStateSnapshot
	if o.observeState != nil {
		snap := o.observeState()
		state = &snap
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.readSeen++
	if o.atRead == nil {
		o.atRead = &hookOrderSnapshot{events: slices.Clone(o.events), status: o.status, body: o.body.String(), flushes: o.flushes}
		o.atFirstRead = state
	}
	o.events = append(o.events, "read:"+name)
}

func (o *hookOrder) snapshot() (*hookOrderSnapshot, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.atRead, o.readSeen
}

func (o *hookOrder) limiterStates() (atWrite, atFirstRead *limiterStateSnapshot) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.atWrite, o.atFirstRead
}

// hookOrderWriter is the response writer of an order test. It records the
// status, the body, and each flush in the order's log.
type hookOrderWriter struct {
	*httptest.ResponseRecorder
	order *hookOrder
}

func (w *hookOrderWriter) WriteHeader(code int) {
	var state *limiterStateSnapshot
	if w.order.observeState != nil {
		snap := w.order.observeState()
		state = &snap
	}
	w.order.mu.Lock()
	if w.order.status == 0 {
		w.order.status = code
		w.order.events = append(w.order.events, "response:"+strconv.Itoa(code))
		w.order.atWrite = state
	}
	w.order.mu.Unlock()
	w.ResponseRecorder.WriteHeader(code)
}

func (w *hookOrderWriter) Write(b []byte) (int, error) {
	w.order.mu.Lock()
	if w.order.status == 0 {
		w.order.status = http.StatusOK
		w.order.events = append(w.order.events, "response:200")
	}
	w.order.body.Write(b)
	w.order.mu.Unlock()
	return w.ResponseRecorder.Write(b)
}

func (w *hookOrderWriter) Flush() {
	w.order.mu.Lock()
	w.order.flushes++
	w.order.events = append(w.order.events, "flush")
	w.order.mu.Unlock()
	w.ResponseRecorder.Flush()
}

// hookOrderStore records the return of a route's store write and the
// notification reads of the feedback hooks in the order's log.
type hookOrderStore struct {
	store.Backend
	order *hookOrder
}

func (s *hookOrderStore) RecordFeedbackReports(ctx context.Context, batch store.FeedbackReportBatch) ([]string, error) {
	created, err := s.Backend.RecordFeedbackReports(ctx, batch)
	s.order.add("write returned")
	return created, err
}

func (s *hookOrderStore) RecordReplyMessage(ctx context.Context, message store.ReplyMessage) (store.FeedbackReport, error) {
	report, err := s.Backend.RecordReplyMessage(ctx, message)
	s.order.add("write returned")
	return report, err
}

func (s *hookOrderStore) ReadFeedbackReports(ctx context.Context, ids []string) ([]store.FeedbackReport, store.FeedbackReportDetails, error) {
	s.order.notificationRead("ReadFeedbackReports")
	return s.Backend.ReadFeedbackReports(ctx, ids)
}

func (s *hookOrderStore) ReadFeedbackReport(ctx context.Context, id string) (store.FeedbackReport, store.FeedbackReportDetails, error) {
	s.order.notificationRead("ReadFeedbackReport")
	return s.Backend.ReadFeedbackReport(ctx, id)
}

func (s *hookOrderStore) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	s.order.notificationRead("CrateNames")
	return s.Backend.CrateNames(ctx, ids)
}

// TestNotificationHookReportAnswersBeforeTheRead proves the report route's
// order: the store write returns, the reservation settles before the answer
// is written, the handler writes and flushes the 202 whose body holds only
// accepted_at, and only then does the off-request notification worker make
// its first read (component-feedback-reports, report route;
// component-production-feedback v9 invariant 27;
// component-operator-notifications invariant 11).
func TestNotificationHookReportAnswersBeforeTheRead(t *testing.T) {
	h := newFeedbackHarness(t)
	notifier, recorder := hookNotifier(h.st)
	limiter, key := h.server.feedbackReports(), feedbackLimiterKey{workspace: "alpha", keyID: h.key.ID}
	order := &hookOrder{
		observeState: func() limiterStateSnapshot {
			return inspectLimiterState(limiter, key, nil)
		},
	}
	h.server.Store = &hookOrderStore{Backend: h.st, order: order}
	h.server.Notifier = notifier
	h.advance(feedbackSignalWindow)
	request := httptest.NewRequest(http.MethodPost, environmentReportPath, strings.NewReader(reportBody(reportEntryJSON("ordered"))))
	request.Header.Set("Authorization", "Bearer "+h.key.Value)
	request.Header.Set("X-Workspace-ID", "alpha")
	writer := &hookOrderWriter{ResponseRecorder: httptest.NewRecorder(), order: order}
	h.handler.ServeHTTP(writer, request)
	waitFeedbackNotifications(t, h.server)
	if writer.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s, want 202", writer.Code, writer.Body)
	}
	at, reads := order.snapshot()
	if at == nil || reads != 1 || recorder.count() == 0 {
		t.Fatalf("notification reads=%d jobs=%d, want one read that notified", reads, recorder.count())
	}
	if !slices.Equal(at.events, []string{"write returned", "response:202", "flush"}) {
		t.Fatalf("before the first notification read: %q, want the write's return, the 202, and the flush", at.events)
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal([]byte(at.body), &answer); err != nil || len(answer) != 1 || answer["accepted_at"] == nil || at.status != http.StatusAccepted || at.flushes != 1 {
		t.Fatalf("at the first notification read: status=%d flushes=%d body=%q, want a flushed 202 with only accepted_at", at.status, at.flushes, at.body)
	}
	atWrite, atFirstRead := order.limiterStates()
	if atWrite == nil || !atWrite.entryExists || !atWrite.pendingNil || atWrite.accepted != 1 {
		t.Fatalf("limiter state at 202 response write = %+v, want settled reservation with 1 accepted arrival", atWrite)
	}
	if atFirstRead == nil || !atFirstRead.entryExists || !atFirstRead.pendingNil || atFirstRead.accepted != 1 {
		t.Fatalf("limiter state at first notification read = %+v, want settled reservation with 1 accepted arrival", atFirstRead)
	}
}

// TestNotificationHookReplyAnswersBeforeTheRead proves the reply route's
// order: RecordReplyMessage returns and the handler writes the 202 with an
// empty JSON object before the off-request notification worker reads the
// crate's name. Returning from the handler lets net/http complete the
// response without flushing or waiting for notification work.
func TestNotificationHookReplyAnswersBeforeTheRead(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	notifier, recorder := hookNotifier(h.st)
	order := &hookOrder{}
	h.server.Store = &hookOrderStore{Backend: h.double, order: order}
	h.server.Notifier = notifier
	request := httptest.NewRequest(http.MethodPost, "/v1/reply/messages", strings.NewReader(replyMessageBody(h.link.Value, store.ReplyMessageProblem, "The export button does nothing.")))
	request.Header.Set("Content-Type", "application/json")
	writer := &hookOrderWriter{ResponseRecorder: httptest.NewRecorder(), order: order}
	h.handler.ServeHTTP(writer, request)
	waitFeedbackNotifications(t, h.server)
	if writer.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s, want 202", writer.Code, writer.Body)
	}
	at, reads := order.snapshot()
	if at == nil || reads != 1 || recorder.count() == 0 {
		t.Fatalf("notification reads=%d jobs=%d, want one name read that notified", reads, recorder.count())
	}
	if !slices.Equal(at.events, []string{"write returned", "response:202"}) {
		t.Fatalf("before the first notification read: %q, want the write's return and the 202", at.events)
	}
	if at.status != http.StatusAccepted || strings.TrimSpace(at.body) != "{}" {
		t.Fatalf("at the first notification read: status=%d body=%q, want a 202 with an empty JSON object", at.status, at.body)
	}
}

// TestNotificationHookReportReadsOncePerRequest counts the hook's reads for
// a request that creates no report, one report, and 50 reports, with more
// than one recipient: one batch read for a request that creates any, none
// otherwise, and no name or single report read (component-operator-
// notifications v6 invariants 11 and 20).
func TestNotificationHookReportReadsOncePerRequest(t *testing.T) {
	for _, n := range []int{0, 1, store.MaxFeedbackReportEntries} {
		h := newFeedbackHarness(t)
		h.acceptReport(reportBody(reportEntryJSON("seed")))
		notifier, recorder := hookNotifier(h.st)
		counter := &hookReadCounter{Backend: h.st}
		h.server.Store = counter
		h.server.Notifier = notifier
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		entries := []string{reportEntryJSON("seed")}
		for i := range n {
			entries = append(entries, reportEntryJSON(fmt.Sprintf("bulk-%02d", i), `"service":"svc-`+strconv.Itoa(i)+`"`))
		}
		if n == store.MaxFeedbackReportEntries {
			entries = entries[1:]
		}
		h.acceptReport(reportBody(entries...))
		waitFeedbackNotifications(t, h.server)
		batch, ids, one, names := counter.reads()
		wantBatch := 0
		if n > 0 {
			wantBatch = 1
		}
		if batch != wantBatch || ids != n || one != 0 || names != 0 {
			t.Fatalf("%d reports: batch reads=%d ids=%d single reads=%d name reads=%d, want %d batch reads", n, batch, ids, one, names, wantBatch)
		}
		people := map[string]bool{}
		for user, list := range pendingDigestEntries(t, h.st, h.ctx) {
			for _, entry := range list {
				if strings.Contains(entry.SourceEventKey, ":feedback_report:") {
					people[user] = true
				}
			}
		}
		if recorder.ofKind("email_send") != n || (n > 0 && len(people)+1 < 2) {
			t.Fatalf("%d reports: emails=%d digest people=%d, want one email each and more than one recipient", n, recorder.ofKind("email_send"), len(people))
		}
		for i, email := range recorder.emails() {
			if want := fmt.Sprintf("Error in Production, service svc-%d. Seen 1 time.", i); !strings.HasPrefix(email.Text, "Request failed\n"+want+"\n") {
				t.Fatalf("%d reports: email %d does not name its report", n, i)
			}
		}
	}
}

// TestNotificationHookReportReadFailures proves each read failure of the
// report route: a failed batch read, a report the read does not return, and
// a blank environment name. Each gives the failed reports the fixed copy and
// one log line with IDs only, the others keep their copy, and the request
// still answers 202 and notifies every report (component-operator-
// notifications v6 invariants 11 and 20).
func TestNotificationHookReportReadFailures(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*hookReadCounter, []string)
		fixed []int
		field string
	}{
		{"the batch read fails", func(c *hookReadCounter, _ []string) {
			c.batchErr = errors.New("read failed: Request failed " + hookSecret)
		}, []int{0, 1}, "report"},
		{"the read leaves out a report", func(c *hookReadCounter, ids []string) { c.omit = map[string]bool{ids[0]: true} }, []int{0}, "report"},
		{"the environment name is blank", func(c *hookReadCounter, _ []string) { c.blankNames = true }, []int{0, 1}, "environment_name"},
	}
	for _, c := range cases {
		h := newFeedbackHarness(t)
		notifier, _ := hookNotifier(h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		counter := &hookReadCounter{Backend: h.st}
		h.server.Store = counter
		h.server.Notifier = notifier
		var ids []string
		edit := c.edit
		// The IDs are known only after the write, so the case edits the
		// counter when the hook's read names them.
		counter.onRead = func(created []string) { ids = created; edit(counter, created) }
		h.acceptReport(reportBody(reportEntryJSON("first"), reportEntryJSON("second")))
		waitFeedbackNotifications(t, h.server)
		if len(ids) != 2 {
			t.Fatalf("%s: the hook read %d IDs, want 2", c.name, len(ids))
		}
		entries := pendingDigestEntries(t, h.st, h.ctx)
		for i, id := range ids {
			wantTitle, wantLine := "Request failed", "Error in Production. Seen 1 time."
			if slices.Contains(c.fixed, i) {
				wantTitle, wantLine = "New feedback report", "A new feedback report is in the Inbox."
			}
			found := 0
			for _, list := range entries {
				for _, entry := range list {
					if entry.SubjectID != id {
						continue
					}
					found++
					if entry.Title != wantTitle || entry.Summary != wantLine || entry.TargetPath != "/w/alpha/inbox?selected="+id {
						t.Fatalf("%s: report %d reads %q / %q", c.name, i, entry.Title, entry.Summary)
					}
				}
			}
			if found == 0 {
				t.Fatalf("%s: report %d notified nobody", c.name, i)
			}
		}
		var failed []string
		for _, i := range c.fixed {
			failed = append(failed, ids[i])
		}
		want := "Feedback email uses fixed text. workspace=alpha environment_id=" + h.environment.ID + " report_id=" + strings.Join(failed, ",") + " outcome=read_failed field=" + c.field
		if lines := logs.feedbackLines(); len(lines) != 1 || lines[0] != want {
			t.Fatalf("%s: log lines %q, want %q", c.name, lines, want)
		}
		requireNoText(t, c.name+" log", logs.all(), "Request failed", hookSecret, "read failed")
	}
}

// TestNotificationHookReplyCrateReadFailures proves the reply route's name
// read failures: a failed read and a crate the read does not return. Each
// sends the fixed copy with one log line that holds IDs only, makes one name
// read and no report read, and the message still answers 202.
func TestNotificationHookReplyCrateReadFailures(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(*replyLinkStoreDouble)
	}{
		{"the name read fails", func(d *replyLinkStoreDouble) { d.crateErr = errors.New("crate read failed " + hookSecret) }},
		{"the read returns no name", func(d *replyLinkStoreDouble) { d.crateMissing = true }},
	} {
		h := newReplyPublicHarness(t, 0, roomy)
		notifier, recorder := hookNotifier(h.st)
		logs := &hookLog{}
		notifier.Logf = logs.logf
		counter := &hookReadCounter{Backend: h.double}
		h.server.Store = counter
		h.server.Notifier = notifier
		feedbackImmediate(t, h.environmentHarness, hookOperator(t, h.environmentHarness))
		c.edit(h.double)
		requireReplyStatus(t, c.name, h.send(h.link.Value, "", "The checkout page shows an error."), http.StatusAccepted)
		waitFeedbackNotifications(t, h.server)
		if batch, _, one, names := counter.reads(); batch != 0 || one != 0 || names != 1 {
			t.Fatalf("%s: batch reads=%d single reads=%d name reads=%d, want one name read", c.name, batch, one, names)
		}
		var reportID string
		for _, list := range pendingDigestEntries(t, h.st, h.ctx) {
			for _, entry := range list {
				reportID = entry.SubjectID
				if entry.Title != "New message" || entry.Summary != "A new message from a reply link is in the Inbox." {
					t.Fatalf("%s: entry reads %q / %q, want the fixed reply copy", c.name, entry.Title, entry.Summary)
				}
			}
		}
		emails := recorder.emails()
		if reportID == "" || len(emails) != 1 || emails[0].Subject != "A new message from a reply link is in the Inbox ("+hookWorkspaceName(t, h.environmentHarness)+")" {
			t.Fatalf("%s: the fixed reply email was not sent", c.name)
		}
		want := "Feedback email uses fixed text. workspace=alpha environment_id= report_id=" + reportID + " outcome=read_failed field=crate_name"
		if lines := logs.feedbackLines(); len(lines) != 1 || lines[0] != want {
			t.Fatalf("%s: log lines %q, want %q", c.name, lines, want)
		}
		requireNoText(t, c.name+" email", []string{emails[0].Subject, emails[0].Text, emails[0].HTML}, "checkout page", hookSecret, h.link.Value)
		requireNoText(t, c.name+" log", logs.all(), "checkout page", hookSecret, h.link.Value, "crate read failed")
	}
}

// intakeRouting serves one operator, "op", who is not the intake's actor.
// "op" keeps the unsaved defaults, the operator's role modes and the
// subscribed task scope, and holds a subscribed row on every task, so a task
// category reaches "op" through the subscription filter
// (req-operator-notifications AC-1.2, AC-3.2). The automatic subscription of
// the intake's creator is accepted and not kept.
type intakeRouting struct{ store.NotificationStore }

func (intakeRouting) GetNotificationPreferences(context.Context, string) (store.NotificationPreferences, error) {
	return store.NotificationPreferences{}, nil
}
func (intakeRouting) ListTaskSubscriptions(_ context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	return []store.TaskSubscription{{WorkspaceID: workspaceID, TaskID: taskID, UserID: "op", State: store.TaskSubscriptionSubscribed}}, nil
}
func (intakeRouting) EnsureTaskSubscription(context.Context, string, string, string, bool, time.Time) error {
	return nil
}
func (intakeRouting) ListNotificationRecipients(context.Context, string) ([]store.NotificationRecipient, error) {
	return []store.NotificationRecipient{{UserID: "op", Email: "op@example.test", Role: core.WorkspaceRoleOperator}}, nil
}
func (intakeRouting) GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error) {
	return core.CallerIdentity{ID: "op", Role: core.WorkspaceRoleOperator}, nil
}
func (intakeRouting) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	return core.Workspace{ID: id, Name: id}, nil
}

func TestNotificationHookIntakeWithPlanOpensPlanApprovalAtTriage(t *testing.T) {
	f := newSessionIntakeFixture(t)
	recorder := &hookRecorder{}
	now := func() time.Time { return time.Now().UTC() }
	f.server.Notifier = &notifications.Router{
		Store: intakeRouting{}, Identities: intakeRouting{}, MailEnabled: true, Enqueue: recorder.enqueue,
		Tasks: notifications.StoreTaskStates(f.store, nil), Now: now, Logf: func(string, ...any) {},
	}
	taskops.InstallWatch(f.server.Notifier.WatchTasks)
	t.Cleanup(func() { taskops.InstallWatch(nil) })
	maintainer := humanIntakeToken(core.WorkspaceRoleMaintainer)
	pending := f.postTaskJSON(t, maintainer, intakeFields(map[string]any{"plan": intakeTestPlan, "plan_approved": false}))
	if pending.status != http.StatusCreated || pending.task.PlanState != core.PlanAwaitingApproval {
		t.Fatalf("intake with a plan status=%d", pending.status)
	}
	// The created task is queued for triage: no reason in a category yet.
	if recorder.count() != 0 {
		t.Fatalf("a queued intake sent %d emails", recorder.count())
	}
	// Triage proceeds through the command plane and opens the plan gate.
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("triage")), "alpha")
	plane := taskops.New(f.store.(taskops.Backend))
	if _, err := plane.Perform(ctx, pending.task.ID, taskops.Command{Kind: core.TaskDispatchStart}); err != nil {
		t.Fatalf("dispatch start failed: %v", err)
	}
	if _, err := plane.Perform(ctx, pending.task.ID, taskops.Command{Kind: core.TaskStageAdvance, TriageProceed: true, ProjectStages: true}); err != nil {
		t.Fatalf("triage proceed failed: %v", err)
	}
	if recorder.count() != 1 || !strings.Contains(recorder.jobs[0].key, ":task:"+pending.task.ID+":plan_approval:event-") {
		t.Fatalf("the plan gate sent %d emails, want one plan_approval", recorder.count())
	}
}

// Automatic task subscriptions of REST and MCP writes
// (req-operator-notifications AC-5.2, AC-5.3, AC-5.4;
// component-operator-notifications invariants 11, 14, and 17; DEC-163(4),
// (5)). Each handler runs through the full router on the memory store for
// two operators of workspace "alpha", "usr_op" and "usr_peer".

const (
	participantToken = "participant-op-token"
	peerToken        = "participant-peer-token"
)

// subscriptionLog wraps the memory store's notification store. It logs each
// subscription write and read in order, can fail every subscription write
// or read, and serves both operators as the workspace's recipients.
type subscriptionLog struct {
	store.NotificationStore
	mu        sync.Mutex
	ops       []string
	ensureErr error
	listErr   error
}

func (l *subscriptionLog) record(op string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ops = append(l.ops, op)
}

func (l *subscriptionLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ops...)
}

func (l *subscriptionLog) EnsureTaskSubscription(ctx context.Context, workspaceID, taskID, userID string, override bool, at time.Time) error {
	l.record("ensure " + taskID + " " + userID)
	if l.ensureErr != nil {
		return l.ensureErr
	}
	return l.NotificationStore.EnsureTaskSubscription(ctx, workspaceID, taskID, userID, override, at)
}

func (l *subscriptionLog) ListTaskSubscriptions(ctx context.Context, workspaceID, taskID string) ([]store.TaskSubscription, error) {
	l.record("list " + taskID)
	if l.listErr != nil {
		return nil, l.listErr
	}
	return l.NotificationStore.ListTaskSubscriptions(ctx, workspaceID, taskID)
}

func (l *subscriptionLog) ListNotificationRecipients(context.Context, string) ([]store.NotificationRecipient, error) {
	return []store.NotificationRecipient{
		{UserID: "usr_op", Email: "op@example.test", Role: core.WorkspaceRoleOperator},
		{UserID: "usr_peer", Email: "peer@example.test", Role: core.WorkspaceRoleOperator},
	}, nil
}

type participationHarness struct {
	t       *testing.T
	st      store.Store
	ctx     context.Context
	server  *Server
	handler http.Handler
	log     *subscriptionLog
	jobs    *hookRecorder
	logs    *[]string
}

// newParticipationHarness serves workspace "alpha" with the repository
// "api" to both operators. With mail on, the notifier routes through the
// subscription log; with mail off it routes nothing and still records
// subscriptions.
func newParticipationHarness(t *testing.T, mail bool, wrap ...func(store.Store) store.Store) *participationHarness {
	t.Helper()
	st := store.NewMemory()
	// The memory store keeps tasks and memberships; a separate volatile
	// backend keeps the notification rows.
	notes := store.NewVolatileBackend()
	t.Cleanup(notes.Close)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")
	for _, user := range []string{"usr_op", "usr_peer"} {
		requireOKHTTP(t, store.SetMemoryWorkspaceMemberRole(st, "alpha", user, core.WorkspaceRoleOperator))
	}
	membership := &membershipFixture{
		workspaces: []core.Workspace{{ID: "alpha", Name: "Alpha"}},
		roles:      map[string]map[string]core.WorkspaceRole{"usr_op": {"alpha": core.WorkspaceRoleOperator}, "usr_peer": {"alpha": core.WorkspaceRoleOperator}},
	}
	cfg := &config.Config{Workspace: "alpha", WorkOrderQueueTimeout: time.Hour, Repos: []config.Repo{{Name: "api", GitHub: "acme/api", Base: "main"}},
		Execution: config.ExecutionPolicy{DefaultPlanState: "not_required"}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}, {}}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, TimeoutText: "1h"}}}}
	provider := func(context.Context) (*config.Config, error) { copied := *cfg; return &copied, nil }
	served := st
	for _, w := range wrap {
		served = w(served)
	}
	server := NewServer(served)
	server.Workspaces, server.Memberships = membership, membership
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider, ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
		return githubtrigger.ReviewTarget{Number: 9, HeadSHA: "head-9"}, nil
	}}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Generated title", nil }
	server.Credentials = staticCredentialVerifier{
		participantToken: {ID: "pat_op", OwnerUserID: "usr_op", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		peerToken:        {ID: "pat_peer", OwnerUserID: "usr_peer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	server.Notifications = notes
	log := &subscriptionLog{NotificationStore: notes}
	jobs := &hookRecorder{}
	var logs []string
	var logMu sync.Mutex
	server.Notifier = &notifications.Router{
		Store: log, Identities: intakeRouting{}, MailEnabled: mail, Enqueue: jobs.enqueue,
		Tasks: notifications.StoreTaskStates(st, nil), Now: func() time.Time { return time.Now().UTC() },
		Logf: func(format string, _ ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			logs = append(logs, format)
		},
	}
	return &participationHarness{t: t, st: st, ctx: ctx, server: server, handler: server.Handler(), log: log, jobs: jobs, logs: &logs}
}

func (h *participationHarness) do(token, method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Workspace-ID", "alpha")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

// task creates one task in "alpha" with the repository "api".
func (h *participationHarness) task(id string, mutate func(*core.Task)) core.Task {
	h.t.Helper()
	task := core.Task{ID: id, Workspace: "alpha", Repo: "api", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: "Task " + id, Body: "Work on " + id,
		State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, CreatedAt: time.Now().UTC()}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}}
	if mutate != nil {
		mutate(&task)
	}
	requireOKHTTP(h.t, h.st.CreateTask(h.ctx, task))
	return task
}

// state is the person's stored subscription state on the task, or empty.
func (h *participationHarness) state(taskID, userID string) string {
	h.t.Helper()
	row, found, err := h.log.NotificationStore.GetTaskSubscription(h.ctx, "alpha", taskID, userID)
	requireOKHTTP(h.t, err)
	if !found {
		return ""
	}
	return row.State
}

func (h *participationHarness) setState(taskID, userID, state string) {
	h.t.Helper()
	_, err := h.log.NotificationStore.SetTaskSubscription(h.ctx, "alpha", taskID, userID, state, time.Now())
	requireOKHTTP(h.t, err)
}

// routeNested routes, from inside the handler's own callback, a task
// occurrence that no person opened, as a dispatcher callback does after its
// write commits.
func (h *participationHarness) routeNested(ctx context.Context, taskID string) {
	h.server.Notifier.Notify(ctx, notifications.Event{WorkspaceID: "alpha", Key: notifications.TaskEventKey(taskID, "plan_approval", "event-nested"),
		Category: notifications.CategoryApprovals, SubjectType: notifications.SubjectTask, SubjectID: taskID, Title: "Nested", Summary: "Nested",
		TargetPath: notifications.TaskPath("alpha", taskID)})
}

// emailedTo counts the immediate emails to the person about the task.
func (h *participationHarness) emailedTo(taskID, userID string) int {
	h.jobs.mu.Lock()
	defer h.jobs.mu.Unlock()
	n := 0
	for _, job := range h.jobs.jobs {
		if strings.Contains(job.key, ":task:"+taskID+":") && strings.HasSuffix(job.key, ":"+userID) {
			n++
		}
	}
	return n
}

// ensuredBeforeListed reports whether the first subscription write of the
// person on the task precedes the first subscription read of the task.
func (h *participationHarness) ensuredBeforeListed(taskID, userID string) bool {
	ops := h.log.snapshot()
	ensured := slices.Index(ops, "ensure "+taskID+" "+userID)
	listed := slices.Index(ops, "list "+taskID)
	return ensured >= 0 && listed > ensured
}

// participationTrigger is one operator participation route
// (component-operator-notifications invariant 17). setup prepares the task
// and the server's callbacks and returns the request; nested is true when
// the route's callback routes an occurrence of the task before the handler
// returns.
type participationTrigger struct {
	name   string
	setup  func(h *participationHarness) (taskID, method, path, body string)
	status int
	nested bool
}

func participationTriggers() []participationTrigger {
	gate := func(kind core.GateKind) func(*core.Task) {
		return func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, kind }
	}
	enforcing := func(task *core.Task) {
		policy := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
		task.SetupContract.Risk, task.ReviewedHeadSHA = &policy, "head"
	}
	recordRisk := func(task *core.Task) {
		policy := riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: riskpolicy.DefaultTable()}
		task.SetupContract.Risk, task.ReviewedHeadSHA = &policy, "head"
	}
	recordedPending := &dispatch.RiskApprovalPending{Recorded: true}
	return []participationTrigger{
		{"gate review", func(h *participationHarness) (string, string, string, string) {
			task := h.task("review", gate(core.GateKindPlanApproval))
			h.server.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, _ core.Intervention) error {
				h.routeNested(ctx, task.ID)
				return nil
			}
			return task.ID, http.MethodPost, "/v1/tasks/review/review", `{"action":"approve","reason_code":"approved"}`
		}, http.StatusAccepted, true},
		{"gate review answering an agent question", func(h *participationHarness) (string, string, string, string) {
			task := h.task("question", gate(core.GateKindJobFailure))
			h.server.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, _ core.Intervention) error {
				h.routeNested(ctx, task.ID)
				return nil
			}
			return task.ID, http.MethodPost, "/v1/tasks/question/review", `{"action":"redirect","reason_code":"answered","comment":"Use the second option."}`
		}, http.StatusAccepted, true},
		{"merge gate approve short of the count", func(h *participationHarness) (string, string, string, string) {
			task := h.task("gate-approve", func(task *core.Task) { gate(core.GateKindMergeApproval)(task); enforcing(task) })
			h.server.OnRecordApproval = func(ctx context.Context, task core.Task, _ core.Actor, _ string) (store.ApprovalEvaluation, error) {
				h.routeNested(ctx, task.ID)
				return store.ApprovalEvaluation{}, recordedPending
			}
			return task.ID, http.MethodPost, "/v1/tasks/gate-approve/review", `{"action":"approve","reason_code":"approved"}`
		}, http.StatusAccepted, true},
		{"record approval short of the count", func(h *participationHarness) (string, string, string, string) {
			task := h.task("approval", func(task *core.Task) { gate(core.GateKindMergeApproval)(task); enforcing(task) })
			h.server.OnRecordApproval = func(ctx context.Context, task core.Task, _ core.Actor, _ string) (store.ApprovalEvaluation, error) {
				h.routeNested(ctx, task.ID)
				return store.ApprovalEvaluation{}, recordedPending
			}
			return task.ID, http.MethodPost, "/v1/tasks/approval/approvals", `{"head_sha":"head"}`
		}, http.StatusAccepted, true},
		{"waive the author approval", func(h *participationHarness) (string, string, string, string) {
			task := h.task("waive", func(task *core.Task) { gate(core.GateKindMergeApproval)(task); enforcing(task) })
			h.server.OnWaiveAuthorApproval = func(ctx context.Context, task core.Task, _ core.Actor, _, _ string) (store.ApprovalEvaluation, bool, error) {
				h.routeNested(ctx, task.ID)
				return store.ApprovalEvaluation{}, true, nil
			}
			return task.ID, http.MethodPost, "/v1/tasks/waive/approvals/waive-author", `{"head_sha":"head","reason":"The author is away."}`
		}, http.StatusOK, true},
		{"raise the risk tier", func(h *participationHarness) (string, string, string, string) {
			task := h.task("risk", recordRisk)
			h.server.OnRiskTierRaised = func(ctx context.Context, taskID string) { h.routeNested(ctx, taskID) }
			return task.ID, http.MethodPost, "/v1/tasks/risk/risk-tier", `{"tier":"high","reason":"touches billing"}`
		}, http.StatusOK, true},
		{"update task context", func(h *participationHarness) (string, string, string, string) {
			requirement, version, err := h.st.CreateRequirement(h.ctx, core.Requirement{ID: "req-hook", Title: "Hook"}, core.RequirementVersion{Content: "# Hook", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "A hook."}}})
			requireOKHTTP(h.t, err)
			_, _, err = h.st.ConfirmRequirementVersion(h.ctx, requirement.ID, version.Version)
			requireOKHTTP(h.t, err)
			task := h.task("context", nil)
			return task.ID, http.MethodPost, "/v1/tasks/context/context", `{"add":{"requirement_ids":["req-hook"]}}`
		}, http.StatusOK, false},
		{"confirm a context proposal", func(h *participationHarness) (string, string, string, string) {
			task := h.proposalTask("confirm")
			return task.ID, http.MethodPost, "/v1/tasks/confirm/context/proposals/requirement/req-proposal/confirm", ""
		}, http.StatusOK, false},
		{"dismiss a context proposal", func(h *participationHarness) (string, string, string, string) {
			task := h.proposalTask("dismiss")
			return task.ID, http.MethodPost, "/v1/tasks/dismiss/context/proposals/requirement/req-proposal/dismiss", ""
		}, http.StatusOK, false},
		{"attach a plan", func(h *participationHarness) (string, string, string, string) {
			task := h.task("plan", func(task *core.Task) {
				task.State, task.NextStage, task.PlanState = core.TaskQueued, core.StageSpec, core.PlanNeeded
			})
			return task.ID, http.MethodPost, "/v1/tasks/plan/plan", mustJSONText(h.t, map[string]any{"plan": intakeTestPlan, "reason": "Use this plan.", "request_id": "plan-1"})
		}, http.StatusOK, false},
		{"add a dependency the task already has", func(h *participationHarness) (string, string, string, string) {
			h.task("blocker", nil)
			task := h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: task.ID, DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "dep-seed"})
			requireOKHTTP(h.t, err)
			return task.ID, http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"blocker","reason":"Needs it again.","request_id":"dep-audit"}`
		}, http.StatusOK, false},
		{"add a dependency", func(h *participationHarness) (string, string, string, string) {
			h.task("blocker", nil)
			task := h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			return task.ID, http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"blocker","reason":"Needs the blocker.","request_id":"dep-1"}`
		}, http.StatusOK, false},
		{"remove a dependency", func(h *participationHarness) (string, string, string, string) {
			h.task("blocker", nil)
			task := h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: task.ID, DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "dep-seed"})
			requireOKHTTP(h.t, err)
			return task.ID, http.MethodDelete, "/v1/tasks/dependent/dependencies/blocker", `{"reason":"Not needed.","request_id":"dep-2"}`
		}, http.StatusOK, false},
		{"change the task policy", func(h *participationHarness) (string, string, string, string) {
			task := h.task("policy", func(task *core.Task) { task.State, task.NextStage = core.TaskQueued, core.StageImplement })
			return task.ID, http.MethodPost, "/v1/tasks/policy/policy", `{"verify_stage":true,"reason":"Verify it.","request_id":"policy-1"}`
		}, http.StatusOK, false},
		{"join a crate", func(h *participationHarness) (string, string, string, string) {
			crate, err := h.st.(store.CrateStore).CreateCrate(h.ctx, store.CrateInput{Name: "Hooks"})
			requireOKHTTP(h.t, err)
			task := h.task("crate-join", nil)
			return task.ID, http.MethodPut, "/v1/tasks/crate-join/crate", mustJSONText(h.t, map[string]any{"crate_id": crate.ID})
		}, http.StatusOK, false},
		{"leave a crate", func(h *participationHarness) (string, string, string, string) {
			crate, err := h.st.(store.CrateStore).CreateCrate(h.ctx, store.CrateInput{Name: "Hooks"})
			requireOKHTTP(h.t, err)
			task := h.task("crate-leave", func(task *core.Task) { task.Crate = &core.TaskCrate{ID: crate.ID} })
			return task.ID, http.MethodDelete, "/v1/tasks/crate-leave/crate", ""
		}, http.StatusOK, false},
		{"attach a branch", func(h *participationHarness) (string, string, string, string) {
			task := h.task("branch", func(task *core.Task) { task.State, task.NextStage = core.TaskQueued, core.StageImplement })
			return task.ID, http.MethodPost, "/v1/tasks/branch/branch", `{"branch":"feature/hooks"}`
		}, http.StatusOK, false},
		{"redispatch", func(h *participationHarness) (string, string, string, string) {
			task := h.task("redispatch", func(task *core.Task) { task.State = core.TaskQueued })
			h.server.OnCreate = func(ctx context.Context, taskID string) { h.routeNested(ctx, taskID) }
			return task.ID, http.MethodPost, "/v1/tasks/redispatch/redispatch", ""
		}, http.StatusAccepted, true},
		{"retry a review round", func(h *participationHarness) (string, string, string, string) {
			task := h.reviewRoundTask("retry", []core.WorkOrderState{core.WorkOrderCompleted, core.WorkOrderTimedOut})
			return task.ID, http.MethodPost, "/v1/tasks/retry/review-round/retry", `{"request_id":"retry-1","reason":"The reviewer timed out."}`
		}, http.StatusOK, false},
		{"recover an interrupted review", func(h *participationHarness) (string, string, string, string) {
			task := h.interruptedReviewTask("interrupted")
			return task.ID, http.MethodPost, "/v1/tasks/interrupted/review-round/recover", `{"request_id":"recover-1"}`
		}, http.StatusOK, false},
		{"add review seats", func(h *participationHarness) (string, string, string, string) {
			task := h.reviewRoundTask("seats", []core.WorkOrderState{core.WorkOrderQueued})
			return task.ID, http.MethodPost, "/v1/tasks/seats/review-round/seats", `{"request_id":"seats-1","reason":"Add a reviewer.","add":1}`
		}, http.StatusOK, false},
		{"fix a merge conflict", func(h *participationHarness) (string, string, string, string) {
			task := h.task("conflict", func(task *core.Task) { task.State = core.TaskApproved })
			h.server.OnConflictFix = func(ctx context.Context, task core.Task) (core.WorkOrder, error) {
				h.routeNested(ctx, task.ID)
				return core.WorkOrder{ID: "conflict-fix", TaskID: task.ID}, nil
			}
			return task.ID, http.MethodPost, "/v1/tasks/conflict/merge-conflict-fix", ""
		}, http.StatusAccepted, true},
		{"merge an approved task short of the count", func(h *participationHarness) (string, string, string, string) {
			task := h.task("merge", func(task *core.Task) { task.State = core.TaskApproved; enforcing(task) })
			h.server.OnMerge = func(ctx context.Context, task core.Task, _ core.Actor) error {
				h.routeNested(ctx, task.ID)
				return recordedPending
			}
			return task.ID, http.MethodPost, "/v1/tasks/merge/merge", ""
		}, http.StatusAccepted, true},
		{"merge at the merge gate", func(h *participationHarness) (string, string, string, string) {
			task := h.task("gate-merge", gate(core.GateKindMergeApproval))
			h.server.OnGateMerge = func(ctx context.Context, task core.Task, _ core.Actor) (core.Task, error) {
				h.routeNested(ctx, task.ID)
				task.State = core.TaskMerged
				return task, nil
			}
			return task.ID, http.MethodPost, "/v1/tasks/gate-merge/merge", ""
		}, http.StatusOK, true},
		{"recover a work order", func(h *participationHarness) (string, string, string, string) {
			task, orderID := h.releasedOrderTask("recover-order")
			return task.ID, http.MethodPost, "/v1/work-orders/" + orderID + "/recover", `{"request_id":"recover-1","direction":"Proceed."}`
		}, http.StatusOK, false},
		{"start over", func(h *participationHarness) (string, string, string, string) {
			task := h.task("restart", nil)
			return task.ID, http.MethodPost, "/v1/tasks/restart/restart", `{"request_id":"restart-1","reason":"Fresh start"}`
		}, http.StatusCreated, false},
	}
}

func mustJSONText(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	requireOKHTTP(t, err)
	return string(data)
}

// proposalTask creates a task with a pending requirement context proposal
// for the confirmed requirement "req-proposal".
func (h *participationHarness) proposalTask(id string) core.Task {
	h.t.Helper()
	requirement, version, err := h.st.CreateRequirement(h.ctx, core.Requirement{ID: "req-proposal", Title: "Proposal"}, core.RequirementVersion{Content: "# Proposal", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "A proposal."}}})
	requireOKHTTP(h.t, err)
	_, _, err = h.st.ConfirmRequirementVersion(h.ctx, requirement.ID, version.Version)
	requireOKHTTP(h.t, err)
	task := h.task(id, nil)
	_, _, err = h.st.ProposeTaskContext(h.ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: requirement.ID,
		Source: core.TaskContextProposalTriage, Justification: "REQ-1 governs it."})
	requireOKHTTP(h.t, err)
	return task
}

// reviewRoundTask creates a task in review whose first round holds one
// seat per state.
func (h *participationHarness) reviewRoundTask(id string, states []core.WorkOrderState) core.Task {
	h.t.Helper()
	task := h.task(id, func(task *core.Task) { task.NextStage = core.StageReview })
	now := time.Now().UTC()
	requireOKHTTP(h.t, h.st.AppendEvent(h.ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 9, "head_sha": "head-9"})}))
	for seat, state := range states {
		orderID := fmt.Sprintf("%s-review-1-seat-%d", task.ID, seat+1)
		requireOKHTTP(h.t, h.st.CreateJob(h.ctx, core.Job{ID: orderID, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}))
		deadline := time.Time{}
		if state == core.WorkOrderTimedOut {
			deadline = now.Add(-time.Minute)
		}
		createMemoryWorkOrderInState(h.t, h.st, h.ctx, core.WorkOrder{ID: orderID, TaskID: task.ID, JobID: orderID, Stage: core.StageReview, State: state, ExecutionDeadline: deadline,
			ReviewRound: 1, ReviewSeat: seat + 1, HeadSHA: "head-9", QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), LastFailureMessage: "worker retries exhausted"})
	}
	return task
}

// interruptedReviewTask creates a task whose review round has a completed
// seat and a seat whose automatic retries stopped.
func (h *participationHarness) interruptedReviewTask(id string) core.Task {
	h.t.Helper()
	task := h.task(id, func(task *core.Task) { task.NextStage = core.StageReview })
	for seat, order := range []core.WorkOrder{{State: core.WorkOrderCompleted}, {State: core.WorkOrderQueued, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired}} {
		orderID := fmt.Sprintf("%s-review-1-seat-%d", task.ID, seat+1)
		order.ID, order.TaskID, order.JobID, order.Stage, order.ReviewRound, order.ReviewSeat = orderID, task.ID, orderID, core.StageReview, 1, seat+1
		requireOKHTTP(h.t, h.st.CreateJob(h.ctx, core.Job{ID: orderID, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}))
		createMemoryWorkOrderInState(h.t, h.st, h.ctx, order)
	}
	return task
}

// releasedOrderTask creates a task whose review order a worker released.
func (h *participationHarness) releasedOrderTask(id string) (core.Task, string) {
	h.t.Helper()
	task := h.task(id, nil)
	orderID := id + "-order"
	requireOKHTTP(h.t, h.st.CreateJob(h.ctx, core.Job{ID: orderID, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}))
	requireOKHTTP(h.t, storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: orderID, TaskID: task.ID, JobID: orderID, Stage: core.StageReview, State: core.WorkOrderQueued}))
	_, err := storetest.For(h.st).ClaimWorkOrder(h.ctx, orderID, core.WorkOrderClaim{SessionID: "child", ClientToken: "secret", ClaimantID: "worker", Lease: time.Minute})
	requireOKHTTP(h.t, err)
	_, err = storetest.For(h.st).ReleaseWorkerClaim(h.ctx, orderID, "worker", core.WorkOrderRelease{SessionID: "child", Outcome: core.WorkOrderOutcomeCancelled, Reason: "worker shutting down"})
	requireOKHTTP(h.t, err)
	return task, orderID
}

// TestParticipationSubscribesTheActingPerson runs every operator
// participation route for a person with no row, a person who unsubscribed,
// and with mail disabled. A committed act subscribes the person before the
// act's routing reads the task's subscriptions, and leaves an unsubscribed
// row as it is. With mail disabled the act records the subscription and
// routing reads nothing (req-operator-notifications AC-5.4;
// component-operator-notifications invariants 11 and 17).
func TestParticipationSubscribesTheActingPerson(t *testing.T) {
	for _, trigger := range participationTriggers() {
		for _, variant := range []struct {
			label string
			mail  bool
			prior string
			want  string
		}{
			{"no row", true, "", store.TaskSubscriptionSubscribed},
			{"unsubscribed", true, store.TaskSubscriptionUnsubscribed, store.TaskSubscriptionUnsubscribed},
			{"mail disabled", false, "", store.TaskSubscriptionSubscribed},
		} {
			h := newParticipationHarness(t, variant.mail)
			taskID, method, path, body := trigger.setup(h)
			if variant.prior != "" {
				h.setState(taskID, "usr_op", variant.prior)
			}
			response := h.do(participantToken, method, path, body)
			if response.Code != trigger.status {
				t.Errorf("%s, %s: status=%d body=%s, want %d", trigger.name, variant.label, response.Code, response.Body, trigger.status)
				continue
			}
			if got := h.state(taskID, "usr_op"); got != variant.want {
				t.Errorf("%s, %s: state = %q, want %q", trigger.name, variant.label, got, variant.want)
			}
			if got := h.state(taskID, "usr_peer"); got != "" {
				t.Errorf("%s, %s: a person who took no part was subscribed", trigger.name, variant.label)
			}
			switch {
			case !variant.mail:
				if h.jobs.count() != 0 || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") }) {
					t.Errorf("%s: disabled mail routed or read subscriptions", trigger.name)
				}
			case trigger.nested && variant.prior == "":
				// The nested occurrence no person opened reaches the person
				// the act subscribed, so routing read the new row.
				if !h.ensuredBeforeListed(taskID, "usr_op") || h.emailedTo(taskID, "usr_op") != 1 {
					t.Errorf("%s: routing ran before the subscription was recorded: %v", trigger.name, h.log.snapshot())
				}
			case trigger.nested:
				if h.emailedTo(taskID, "usr_op") != 0 {
					t.Errorf("%s: a person who unsubscribed was notified", trigger.name)
				}
			}
		}
	}
}

// A refused or failed act commits nothing and subscribes nobody, the
// retired setup route included, which answers 410 and writes nothing
// (component-operator-notifications invariant 17).
func TestParticipationRefusalsSubscribeNobody(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(h *participationHarness) (taskID, method, path, body string)
		status int
	}{
		{"refused gate review", func(h *participationHarness) (string, string, string, string) {
			task := h.task("review", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindPlanApproval })
			h.server.OnIntervention = func(context.Context, core.Task, core.Job, core.Intervention) error {
				return &core.ErrInvalidTransition{From: string(core.TaskAwaiting), Command: string(core.TaskInterventionApproveReview)}
			}
			return task.ID, http.MethodPost, "/v1/tasks/review/review", `{"action":"approve","reason_code":"approved"}`
		}, http.StatusConflict},
		{"merge whose approval does not count", func(h *participationHarness) (string, string, string, string) {
			task := h.task("merge", func(task *core.Task) { task.State = core.TaskApproved })
			h.server.OnMerge = func(context.Context, core.Task, core.Actor) error {
				return &dispatch.RiskApprovalPending{Reason: "the author is not trusted"}
			}
			return task.ID, http.MethodPost, "/v1/tasks/merge/merge", ""
		}, http.StatusConflict},
		{"gate merge at an unready head", func(h *participationHarness) (string, string, string, string) {
			task := h.task("gate-merge", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval })
			h.server.OnGateMerge = func(_ context.Context, task core.Task, _ core.Actor) (core.Task, error) {
				return task, &dispatch.ErrGateMergeNotReady{State: "BLOCKED"}
			}
			return task.ID, http.MethodPost, "/v1/tasks/gate-merge/merge", ""
		}, http.StatusConflict},
		{"refused approval", func(h *participationHarness) (string, string, string, string) {
			task := h.task("approval", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval })
			h.server.OnRecordApproval = func(context.Context, core.Task, core.Actor, string) (store.ApprovalEvaluation, error) {
				return store.ApprovalEvaluation{}, store.Refusef("the head is not the reviewed head")
			}
			return task.ID, http.MethodPost, "/v1/tasks/approval/approvals", `{"head_sha":"other"}`
		}, http.StatusConflict},
		{"refused conflict fix", func(h *participationHarness) (string, string, string, string) {
			task := h.task("conflict", nil)
			h.server.OnConflictFix = func(context.Context, core.Task) (core.WorkOrder, error) {
				return core.WorkOrder{}, store.Refusef("no merge conflict to fix")
			}
			return task.ID, http.MethodPost, "/v1/tasks/conflict/merge-conflict-fix", ""
		}, http.StatusConflict},
		{"dependency on a missing task", func(h *participationHarness) (string, string, string, string) {
			task := h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			return task.ID, http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"missing","reason":"Needs it.","request_id":"dep-1"}`
		}, http.StatusNotFound},
		{"redispatch of a running task", func(h *participationHarness) (string, string, string, string) {
			task := h.task("redispatch", nil)
			return task.ID, http.MethodPost, "/v1/tasks/redispatch/redispatch", ""
		}, http.StatusConflict},
		{"retired setup change", func(h *participationHarness) (string, string, string, string) {
			task := h.task("setup", nil)
			return task.ID, http.MethodPost, "/v1/tasks/setup/setup", `{"setup":"default"}`
		}, http.StatusGone},
	}
	for _, c := range cases {
		h := newParticipationHarness(t, true)
		taskID, method, path, body := c.setup(h)
		if response := h.do(participantToken, method, path, body); response.Code != c.status {
			t.Errorf("%s: status=%d body=%s, want %d", c.name, response.Code, response.Body, c.status)
			continue
		}
		if got := h.state(taskID, "usr_op"); got != "" || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "ensure ") }) {
			t.Errorf("%s: a refused act wrote a subscription (%q)", c.name, got)
		}
	}
}

// A failed subscription write is logged and changes nothing else: the act
// answers as before, and the barrier still releases the act's routing
// (DEC-163(4); component-operator-notifications invariant 11). A failed
// subscription read skips that event's routing and never fails the act.
func TestParticipationSubscriptionFailuresAreAdvisory(t *testing.T) {
	trigger := participationTriggers()[0]
	h := newParticipationHarness(t, true)
	h.log.ensureErr = errors.New("subscription write failed")
	taskID, method, path, body := trigger.setup(h)
	if response := h.do(participantToken, method, path, body); response.Code != trigger.status {
		t.Fatalf("a failed subscription write changed the answer: status=%d", response.Code)
	}
	if h.state(taskID, "usr_op") != "" || !slices.Contains(*h.logs, "task subscription not recorded: the write failed. workspace=%s task=%s error=%q") {
		t.Fatalf("the failed subscription write was not logged")
	}
	if !slices.Contains(h.log.snapshot(), "list "+taskID) {
		t.Fatalf("a failed subscription write held the act's routing")
	}

	h = newParticipationHarness(t, true)
	h.log.listErr = errors.New("subscription read failed")
	taskID, method, path, body = trigger.setup(h)
	h.setState(taskID, "usr_peer", store.TaskSubscriptionSubscribed)
	if response := h.do(participantToken, method, path, body); response.Code != trigger.status {
		t.Fatalf("a failed subscription read changed the answer: status=%d", response.Code)
	}
	if h.jobs.count() != 0 || !slices.Contains(*h.logs, "notification not routed: the task subscription read failed. workspace=%s category=%s error=%q") {
		t.Fatalf("a failed subscription read did not skip the event with a log line")
	}
	if h.state(taskID, "usr_op") != store.TaskSubscriptionSubscribed {
		t.Fatalf("a failed subscription read stopped the subscription write")
	}
}

// The person the act subscribed is still suppressed from the occurrence the
// same act opened, and another subscriber is notified
// (req-operator-notifications AC-3.1).
func TestParticipationKeepsSelfActionSuppression(t *testing.T) {
	h := newParticipationHarness(t, true)
	h.task("review", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindPlanApproval })
	h.setState("review", "usr_peer", store.TaskSubscriptionSubscribed)
	h.server.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, _ core.Intervention) error {
		h.server.Notifier.Notify(ctx, notifications.Event{WorkspaceID: "alpha", Key: notifications.TaskEventKey(task.ID, "plan_approval", "event-own"),
			ActorUserID: notifications.ActorUserID(ctx), Category: notifications.CategoryApprovals, SubjectType: notifications.SubjectTask, SubjectID: task.ID,
			Title: "Own", Summary: "Own", TargetPath: notifications.TaskPath("alpha", task.ID)})
		return nil
	}
	if response := h.do(participantToken, http.MethodPost, "/v1/tasks/review/review", `{"action":"approve","reason_code":"approved"}`); response.Code != http.StatusAccepted {
		t.Fatalf("review status=%d body=%s", response.Code, response.Body)
	}
	if h.state("review", "usr_op") != store.TaskSubscriptionSubscribed || h.emailedTo("review", "usr_op") != 0 || h.emailedTo("review", "usr_peer") != 1 {
		t.Fatalf("self-action suppression changed: op emails=%d peer emails=%d", h.emailedTo("review", "usr_op"), h.emailedTo("review", "usr_peer"))
	}
}

// A person who creates a task is subscribed to it through REST, MCP, a
// planning bundle approval, and starting a task over; a replay creates
// nothing and subscribes nobody; a task a system actor creates records no
// creator subscription. Mail need not be configured
// (req-operator-notifications AC-5.2; component-operator-notifications
// invariants 11 and 17).
func TestCreatorSubscriptions(t *testing.T) {
	for _, mail := range []bool{true, false} {
		h := newParticipationHarness(t, mail)
		ensures := func() int {
			return len(slices.DeleteFunc(h.log.snapshot(), func(op string) bool { return !strings.HasPrefix(op, "ensure ") }))
		}

		rest := h.do(participantToken, http.MethodPost, "/v1/tasks", `{"body":"REST task","repo":"api"}`)
		var created core.Task
		if rest.Code != http.StatusCreated || json.Unmarshal(rest.Body.Bytes(), &created) != nil || h.state(created.ID, "usr_op") != store.TaskSubscriptionSubscribed {
			t.Fatalf("mail=%v: a REST creation did not subscribe its creator (status=%d)", mail, rest.Code)
		}

		mcp := func() (core.Task, bool) {
			payload := mustJSONText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "create_task",
				"arguments": map[string]any{"workspace_id": "alpha", "body": "MCP task", "repo": "api", "idempotency_key": "mcp-hook"}}})
			response := h.do(peerToken, http.MethodPost, "/mcp", payload)
			var envelope struct {
				Result struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			var result struct {
				Task    core.Task `json:"task"`
				Created bool      `json:"created"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil || len(envelope.Result.Content) != 1 ||
				json.Unmarshal([]byte(envelope.Result.Content[0].Text), &result) != nil {
				t.Fatalf("mail=%v: MCP create_task failed: %s", mail, response.Body)
			}
			return result.Task, result.Created
		}
		first, fresh := mcp()
		if !fresh || h.state(first.ID, "usr_peer") != store.TaskSubscriptionSubscribed || h.state(first.ID, "usr_op") != "" {
			t.Fatalf("mail=%v: an MCP creation did not subscribe only its creator", mail)
		}
		before := ensures()
		if replay, fresh := mcp(); fresh || replay.ID != first.ID || ensures() != before {
			t.Fatalf("mail=%v: an MCP intake replay subscribed again", mail)
		}

		system := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("github")), "alpha")
		result, err := h.server.createTaskRecord(system, createTaskReq{Body: "Issue task", Repo: "api", Source: "github"}, "github-issue-1", "github")
		if err != nil || !result.Created || ensures() != before {
			t.Fatalf("mail=%v: a system-created task recorded a creator subscription", mail)
		}

		session, err := h.st.CreatePlanningSession(h.ctx, core.PlanningSession{ID: "hook-session", Goal: core.PlanningGoalBundle})
		requireOKHTTP(t, err)
		decision, err := h.st.ProposeDecision(h.ctx, core.Decision{Statement: "Keep one queue.", Context: "Bundle fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		requireOKHTTP(t, err)
		bundle, err := h.st.CreatePlanningBundle(h.ctx, core.PlanningBundle{ID: "hook-bundle", SessionID: session.ID, Title: "Bundle",
			Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleDecision, ID: decision.ID}},
			Tasks:     []core.PlanningBundleTask{{MemberID: "one", Repo: "api", Title: "One", Body: "First"}, {MemberID: "two", Repo: "api", Title: "Two", Body: "Second"}}})
		requireOKHTTP(t, err)
		approved := h.do(participantToken, http.MethodPost, "/v1/planning-bundles/"+bundle.ID+"/approve", "")
		var approvedBundle core.PlanningBundle
		if approved.Code != http.StatusOK || json.Unmarshal(approved.Body.Bytes(), &approvedBundle) != nil || len(approvedBundle.Tasks) != 2 {
			t.Fatalf("mail=%v: bundle approval status=%d body=%s", mail, approved.Code, approved.Body)
		}
		for _, member := range approvedBundle.Tasks {
			if member.CreatedTaskID == "" || h.state(member.CreatedTaskID, "usr_op") != store.TaskSubscriptionSubscribed {
				t.Fatalf("mail=%v: a bundle member did not subscribe the approving person", mail)
			}
		}
		before = ensures()
		if again := h.do(participantToken, http.MethodPost, "/v1/planning-bundles/"+bundle.ID+"/approve", ""); again.Code >= 500 || ensures() != before {
			t.Fatalf("mail=%v: approving an approved bundle subscribed again (status=%d)", mail, again.Code)
		}

		h.task("restart", nil)
		restart := func() *httptest.ResponseRecorder {
			return h.do(participantToken, http.MethodPost, "/v1/tasks/restart/restart", `{"request_id":"restart-1","reason":"Fresh start"}`)
		}
		started := restart()
		var startResult core.TaskStartOverResult
		if started.Code != http.StatusCreated || json.Unmarshal(started.Body.Bytes(), &startResult) != nil || !startResult.Created {
			t.Fatalf("mail=%v: start over status=%d body=%s", mail, started.Code, started.Body)
		}
		if h.state(startResult.Successor.ID, "usr_op") != store.TaskSubscriptionSubscribed || h.state("restart", "usr_op") != store.TaskSubscriptionSubscribed {
			t.Fatalf("mail=%v: starting over did not subscribe the person to both tasks", mail)
		}
		before = ensures()
		if replay := restart(); replay.Code != http.StatusOK || ensures() != before {
			t.Fatalf("mail=%v: a start-over replay subscribed again (status=%d)", mail, replay.Code)
		}
	}
}

// An assignment subscribes the assignee and replaces an unsubscribed row; a
// change of assignee or a cleared assignment leaves every earlier
// subscriber subscribed; the person who assigns is not subscribed by the
// assignment alone. REST and MCP both record it, with mail disabled too
// (req-operator-notifications AC-5.3; component-operator-notifications
// invariants 11 and 17).
func TestAssignmentSubscriptions(t *testing.T) {
	for _, mail := range []bool{true, false} {
		h := newParticipationHarness(t, mail)
		h.task("assigned", nil)
		h.setState("assigned", "usr_peer", store.TaskSubscriptionUnsubscribed)
		assign := func(user string) {
			t.Helper()
			if response := h.do(participantToken, http.MethodPut, "/v1/tasks/assigned/assignee", mustJSONText(t, map[string]string{"assignee_user_id": user})); response.Code != http.StatusOK {
				t.Fatalf("mail=%v: assign %q status=%d body=%s", mail, user, response.Code, response.Body)
			}
		}
		assign("usr_peer")
		if h.state("assigned", "usr_peer") != store.TaskSubscriptionSubscribed || h.state("assigned", "usr_op") != "" {
			t.Fatalf("mail=%v: the assignment did not replace the assignee's opt-out, or subscribed the assigner", mail)
		}
		assign("usr_op")
		assign("")
		if h.state("assigned", "usr_peer") != store.TaskSubscriptionSubscribed || h.state("assigned", "usr_op") != store.TaskSubscriptionSubscribed {
			t.Fatalf("mail=%v: a change or clear of the assignee removed an earlier subscriber", mail)
		}
		// A failed assignment subscribes nobody.
		if response := h.do(participantToken, http.MethodPut, "/v1/tasks/missing/assignee", `{"assignee_user_id":"usr_peer"}`); response.Code != http.StatusBadRequest || h.state("missing", "usr_peer") != "" {
			t.Fatalf("mail=%v: a failed assignment status=%d", mail, response.Code)
		}

		// MCP set_assignee reaches the command plane directly; the daemon's
		// installed watch gives it the assignment hook.
		h.task("mcp-assigned", nil)
		h.setState("mcp-assigned", "usr_peer", store.TaskSubscriptionUnsubscribed)
		taskops.InstallWatch(h.server.Notifier.WatchTasks)
		payload := mustJSONText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "set_assignee",
			"arguments": map[string]any{"workspace_id": "alpha", "task_id": "mcp-assigned", "assignee_user_id": "usr_peer"}}})
		response := h.do(participantToken, http.MethodPost, "/mcp", payload)
		taskops.InstallWatch(nil)
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `"isError":true`) || h.state("mcp-assigned", "usr_peer") != store.TaskSubscriptionSubscribed {
			t.Fatalf("mail=%v: an MCP assignment did not subscribe the assignee: %s", mail, response.Body)
		}
	}
}

// A repeated assignment of the same member changes nothing, so it runs no
// assignment hook and keeps the assignee's later opt-out, on REST and on
// MCP, with mail on and off. A real change afterwards still subscribes the
// new assignee (review finding 5; component-operator-notifications
// invariant 17).
func TestRepeatedAssignmentKeepsAnOptOut(t *testing.T) {
	for _, mail := range []bool{true, false} {
		h := newParticipationHarness(t, mail)
		h.task("repeat", nil)
		assign := func(user string) {
			t.Helper()
			if response := h.do(participantToken, http.MethodPut, "/v1/tasks/repeat/assignee", mustJSONText(t, map[string]string{"assignee_user_id": user})); response.Code != http.StatusOK {
				t.Fatalf("mail=%v: assign %q status=%d body=%s", mail, user, response.Code, response.Body)
			}
		}
		assign("usr_peer")
		if h.state("repeat", "usr_peer") != store.TaskSubscriptionSubscribed {
			t.Fatalf("mail=%v: the first assignment did not subscribe the assignee", mail)
		}
		h.setState("repeat", "usr_peer", store.TaskSubscriptionUnsubscribed)
		assign("usr_peer")
		if h.state("repeat", "usr_peer") != store.TaskSubscriptionUnsubscribed {
			t.Fatalf("mail=%v: a repeated assignment replaced the assignee's opt-out", mail)
		}
		taskops.InstallWatch(h.server.Notifier.WatchTasks)
		payload := mustJSONText(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "set_assignee",
			"arguments": map[string]any{"workspace_id": "alpha", "task_id": "repeat", "assignee_user_id": "usr_peer"}}})
		response := h.do(participantToken, http.MethodPost, "/mcp", payload)
		taskops.InstallWatch(nil)
		// The repeated MCP assignment must succeed as a tool result: a
		// JSON-RPC error would leave the opt-out unchanged without running
		// the assignment at all.
		if response.Code != http.StatusOK {
			t.Fatalf("mail=%v: MCP status=%d body=%s", mail, response.Code, response.Body)
		}
		text, isError := decodeMCPToolText(t, response.Body.Bytes())
		var repeated core.Task
		if isError || json.Unmarshal([]byte(text), &repeated) != nil || repeated.ID != "repeat" || repeated.Assignee == nil || repeated.Assignee.UserID != "usr_peer" {
			t.Fatalf("mail=%v: the repeated MCP assignment did not succeed: isError=%v text=%s", mail, isError, text)
		}
		if h.state("repeat", "usr_peer") != store.TaskSubscriptionUnsubscribed {
			t.Fatalf("mail=%v: a repeated MCP assignment replaced the opt-out: %s", mail, response.Body)
		}
		assign("usr_op")
		if h.state("repeat", "usr_op") != store.TaskSubscriptionSubscribed || h.state("repeat", "usr_peer") != store.TaskSubscriptionUnsubscribed {
			t.Fatalf("mail=%v: a real change did not subscribe the new assignee, or changed the earlier opt-out", mail)
		}
	}
}

// Commit-error paths (component-operator-notifications v4 invariant 17,
// "Automatic subscription recording runs on committed task mutations"; plan
// v3, "Approved revision: committed writes followed by errors"). Each
// trigger's write commits and then the call fails: the act still subscribes
// the person, before routing is released, and answers exactly as the same
// error does when nothing committed.

var errReadAfterCommit = errors.New("read after commit failed")

// commitErrorStore wraps the memory store. In "committed" mode each wrapped
// write commits through the memory store, routes a nested occurrence of its
// task, and then answers the committed result of a failed read after the
// commit. In "precommit" mode it commits nothing and answers the same read
// error alone. With no mode it passes every call through.
type commitErrorStore struct {
	crateBackend
	mode  string
	route func(ctx context.Context, taskID string)
}

func (s *commitErrorStore) committed(ctx context.Context, taskID string) {
	if s.route != nil {
		s.route(ctx, taskID)
	}
}

func (s *commitErrorStore) SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error) {
	switch s.mode {
	case "interleave-clear", "interleave-reassign":
		// The assignment commits and is noted as the durable backends note
		// it right after their commit. A concurrent request then clears or
		// reassigns the task before this request's read.
		task, err := s.crateBackend.SetTaskAssigneeCommand(ctx, lease, id, assigneeUserID, assigneeCompanionID)
		if err != nil {
			return task, err
		}
		taskops.NoteCommittedAssignment(ctx, core.Task{ID: id, Workspace: task.Workspace, Assignee: task.Assignee})
		s.committed(ctx, id)
		concurrent := ""
		if s.mode == "interleave-reassign" {
			concurrent = "usr_op"
		}
		if _, err := s.crateBackend.SetTaskAssigneeCommand(ctx, lease, id, concurrent, ""); err != nil {
			return core.Task{}, err
		}
		return s.crateBackend.GetTask(ctx, id)
	case "precommit":
		return core.Task{}, errReadAfterCommit
	case "committed":
		task, err := s.crateBackend.SetTaskAssigneeCommand(ctx, lease, id, assigneeUserID, assigneeCompanionID)
		if err != nil {
			return task, err
		}
		s.committed(ctx, id)
		return core.Task{}, &taskops.CommittedAssignmentError{Task: core.Task{ID: id, Workspace: task.Workspace, Assignee: task.Assignee}, Err: errReadAfterCommit}
	}
	return s.crateBackend.SetTaskAssigneeCommand(ctx, lease, id, assigneeUserID, assigneeCompanionID)
}

func (s *commitErrorStore) UpdateTaskContext(ctx context.Context, taskID string, change store.TaskContextChange) (core.TaskContext, error) {
	switch s.mode {
	case "precommit":
		return core.TaskContext{}, errReadAfterCommit
	case "committed":
		if _, err := s.crateBackend.UpdateTaskContext(ctx, taskID, change); err != nil {
			return core.TaskContext{}, err
		}
		s.committed(ctx, taskID)
		return core.TaskContext{}, &store.TaskContextCommittedError{Err: errReadAfterCommit}
	}
	return s.crateBackend.UpdateTaskContext(ctx, taskID, change)
}

func (s *commitErrorStore) AddTaskDependency(ctx context.Context, request store.DependencyAdditionRequest) (store.DependencyAdditionResult, error) {
	switch s.mode {
	case "precommit":
		return store.DependencyAdditionResult{}, errReadAfterCommit
	case "committed":
		result, err := s.crateBackend.AddTaskDependency(ctx, request)
		if err != nil {
			return result, err
		}
		s.committed(ctx, request.TaskID)
		return store.DependencyAdditionResult{RequestID: request.RequestID, Added: result.Added}, errReadAfterCommit
	}
	return s.crateBackend.AddTaskDependency(ctx, request)
}

func (s *commitErrorStore) RemoveTaskDependency(ctx context.Context, request store.DependencyRemovalRequest) (store.DependencyRemovalResult, error) {
	switch s.mode {
	case "precommit":
		return store.DependencyRemovalResult{}, errReadAfterCommit
	case "committed":
		result, err := s.crateBackend.RemoveTaskDependency(ctx, request)
		if err != nil {
			return result, err
		}
		s.committed(ctx, request.TaskID)
		return store.DependencyRemovalResult{RequestID: request.RequestID, Removed: result.Removed}, errReadAfterCommit
	}
	return s.crateBackend.RemoveTaskDependency(ctx, request)
}

func (s *commitErrorStore) ClearTaskCrate(ctx context.Context, taskID string) (core.Task, error) {
	switch s.mode {
	case "precommit":
		return core.Task{}, errReadAfterCommit
	case "committed":
		if _, err := s.crateBackend.ClearTaskCrate(ctx, taskID); err != nil {
			return core.Task{}, err
		}
		s.committed(ctx, taskID)
		return core.Task{}, &store.CrateMoveCommittedError{Err: errReadAfterCommit}
	}
	return s.crateBackend.ClearTaskCrate(ctx, taskID)
}

// commitErrorTrigger is one trigger whose write can commit and then fail.
// setup prepares the task and returns the request; for a dispatcher
// trigger it installs a callback that, when committed is true, records an
// event, routes a nested occurrence, and returns the dispatcher's committed
// error, and otherwise returns plain, the same error before any write.
// subscriber is the person the act subscribes and override its rule;
// committedWrite reports whether the write is stored.
type commitErrorTrigger struct {
	name           string
	setup          func(h *participationHarness, committed bool) (taskID, method, path, body string)
	subscriber     string
	committedWrite func(h *participationHarness, taskID string) bool
}

// dispatcherCommit records the stand-in for a dispatcher's committed write
// and routes a nested occurrence of the task from inside the callback.
func (h *participationHarness) dispatcherCommit(ctx context.Context, taskID string) {
	h.t.Helper()
	requireOKHTTP(h.t, h.st.AppendEvent(h.ctx, core.Event{TaskID: taskID, Kind: "test.committed_write", Payload: core.JSONPayload(map[string]any{})}))
	h.routeNested(ctx, taskID)
}

func (h *participationHarness) eventCount(taskID, kind string) int {
	h.t.Helper()
	count, err := h.st.CountEvents(h.ctx, taskID, kind)
	requireOKHTTP(h.t, err)
	return count
}

func commitErrorTriggers() []commitErrorTrigger {
	enforcingGate := func(task *core.Task) {
		policy := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
		task.State, task.GateKind, task.SetupContract.Risk, task.ReviewedHeadSHA = core.TaskAwaiting, core.GateKindMergeApproval, &policy, "head"
	}
	dispatcherWrite := func(h *participationHarness, taskID string) bool {
		return h.eventCount(taskID, "test.committed_write") == 1
	}
	refusal := store.Refusef("the forge refused the merge")
	return []commitErrorTrigger{
		{"setTaskAssignee", func(h *participationHarness, _ bool) (string, string, string, string) {
			h.task("assign", nil)
			h.setState("assign", "usr_peer", store.TaskSubscriptionUnsubscribed)
			return "assign", http.MethodPut, "/v1/tasks/assign/assignee", `{"assignee_user_id":"usr_peer"}`
		}, "usr_peer", func(h *participationHarness, taskID string) bool {
			task, err := h.st.GetTask(h.ctx, taskID)
			return err == nil && task.Assignee != nil && task.Assignee.UserID == "usr_peer"
		}},
		{"updateTaskContext", func(h *participationHarness, _ bool) (string, string, string, string) {
			requirement, version, err := h.st.CreateRequirement(h.ctx, core.Requirement{ID: "req-hook", Title: "Hook"}, core.RequirementVersion{Content: "# Hook", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "A hook."}}})
			requireOKHTTP(h.t, err)
			_, _, err = h.st.ConfirmRequirementVersion(h.ctx, requirement.ID, version.Version)
			requireOKHTTP(h.t, err)
			h.task("context", nil)
			return "context", http.MethodPost, "/v1/tasks/context/context", `{"add":{"requirement_ids":["req-hook"]}}`
		}, "usr_op", func(h *participationHarness, taskID string) bool {
			attached, err := store.TaskContextForTask(h.ctx, h.st, taskID)
			return err == nil && len(attached.Requirements) == 1
		}},
		{"addTaskDependency", func(h *participationHarness, _ bool) (string, string, string, string) {
			h.task("blocker", nil)
			h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			return "dependent", http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"blocker","reason":"Needs it.","request_id":"dep-1"}`
		}, "usr_op", func(h *participationHarness, taskID string) bool {
			task, err := h.st.GetTask(h.ctx, taskID)
			return err == nil && len(task.Dependencies) == 1
		}},
		{"addTaskDependency on an existing edge", func(h *participationHarness, _ bool) (string, string, string, string) {
			// A fresh request on an edge that already exists commits its
			// audit record only; that record is the person's committed
			// dependency action (component-operator-notifications
			// invariant 17).
			h.task("blocker", nil)
			h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "dependent", DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "dep-seed"})
			requireOKHTTP(h.t, err)
			return "dependent", http.MethodPost, "/v1/tasks/dependent/dependencies", `{"depends_on_task_id":"blocker","reason":"Needs it again.","request_id":"dep-audit"}`
		}, "usr_op", func(h *participationHarness, taskID string) bool {
			// A recorded request ID refuses other inputs; an unrecorded one
			// records them.
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: taskID, DependsOnTaskID: "blocker", Reason: "Other inputs.", RequestID: "dep-audit"})
			return errors.Is(err, store.ErrTaskDependencyConflict)
		}},
		{"removeTaskDependency", func(h *participationHarness, _ bool) (string, string, string, string) {
			h.task("blocker", nil)
			h.task("dependent", func(task *core.Task) { task.State = core.TaskQueued })
			_, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "dependent", DependsOnTaskID: "blocker", Reason: "Needs it.", RequestID: "dep-seed"})
			requireOKHTTP(h.t, err)
			return "dependent", http.MethodDelete, "/v1/tasks/dependent/dependencies/blocker", `{"reason":"Not needed.","request_id":"dep-2"}`
		}, "usr_op", func(h *participationHarness, taskID string) bool {
			task, err := h.st.GetTask(h.ctx, taskID)
			return err == nil && len(task.Dependencies) == 0
		}},
		{"clearTaskCrate", func(h *participationHarness, _ bool) (string, string, string, string) {
			crate, err := h.st.(store.CrateStore).CreateCrate(h.ctx, store.CrateInput{Name: "Hooks"})
			requireOKHTTP(h.t, err)
			h.task("crate-leave", func(task *core.Task) { task.Crate = &core.TaskCrate{ID: crate.ID} })
			return "crate-leave", http.MethodDelete, "/v1/tasks/crate-leave/crate", ""
		}, "usr_op", func(h *participationHarness, taskID string) bool {
			task, err := h.st.GetTask(h.ctx, taskID)
			return err == nil && task.Crate == nil
		}},
		{"recordTaskApproval", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("approval", enforcingGate)
			h.server.OnRecordApproval = func(ctx context.Context, task core.Task, _ core.Actor, _ string) (store.ApprovalEvaluation, error) {
				if !committed {
					return store.ApprovalEvaluation{}, errReadAfterCommit
				}
				h.dispatcherCommit(ctx, task.ID)
				return store.ApprovalEvaluation{}, &dispatch.ApprovalRecordedError{Err: errReadAfterCommit}
			}
			return "approval", http.MethodPost, "/v1/tasks/approval/approvals", `{"head_sha":"head"}`
		}, "usr_op", dispatcherWrite},
		{"reviewTask merge-gate approval", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("gate-approve", enforcingGate)
			h.server.OnRecordApproval = func(ctx context.Context, task core.Task, _ core.Actor, _ string) (store.ApprovalEvaluation, error) {
				if !committed {
					return store.ApprovalEvaluation{}, errReadAfterCommit
				}
				h.dispatcherCommit(ctx, task.ID)
				return store.ApprovalEvaluation{}, &dispatch.ApprovalRecordedError{Err: errReadAfterCommit}
			}
			return "gate-approve", http.MethodPost, "/v1/tasks/gate-approve/review", `{"action":"approve","reason_code":"approved"}`
		}, "usr_op", dispatcherWrite},
		{"mergeTask", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("merge", func(task *core.Task) { task.State = core.TaskApproved })
			h.server.OnMerge = func(ctx context.Context, task core.Task, _ core.Actor) error {
				if !committed {
					return refusal
				}
				h.dispatcherCommit(ctx, task.ID)
				return &dispatch.MergeAttemptRecordedError{Err: refusal}
			}
			return "merge", http.MethodPost, "/v1/tasks/merge/merge", ""
		}, "usr_op", dispatcherWrite},
		{"mergeTaskAtGate", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("gate-merge", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindMergeApproval })
			unconfirmed := fmt.Errorf("%w: pull request acme/api#9 is not merged", dispatch.ErrGateMergeUnconfirmed)
			h.server.OnGateMerge = func(ctx context.Context, task core.Task, _ core.Actor) (core.Task, error) {
				if !committed {
					return core.Task{}, unconfirmed
				}
				h.dispatcherCommit(ctx, task.ID)
				return core.Task{}, &dispatch.MergeAttemptRecordedError{Err: unconfirmed}
			}
			return "gate-merge", http.MethodPost, "/v1/tasks/gate-merge/merge", ""
		}, "usr_op", dispatcherWrite},
		{"fixMergeConflict", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("conflict", func(task *core.Task) { task.State = core.TaskApproved })
			h.server.OnConflictFix = func(ctx context.Context, task core.Task) (core.WorkOrder, error) {
				if !committed {
					return core.WorkOrder{}, dispatch.ErrConflictFixNotDispatched
				}
				h.dispatcherCommit(ctx, task.ID)
				return core.WorkOrder{}, &dispatch.ConflictFixRecordedError{Err: dispatch.ErrConflictFixNotDispatched}
			}
			return "conflict", http.MethodPost, "/v1/tasks/conflict/merge-conflict-fix", ""
		}, "usr_op", dispatcherWrite},
		{"reviewTask intervention", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("review", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindPlanApproval })
			h.server.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, _ core.Intervention) error {
				if !committed {
					return errReadAfterCommit
				}
				h.dispatcherCommit(ctx, task.ID)
				return &dispatch.InterventionCommittedError{Err: errReadAfterCommit}
			}
			return "review", http.MethodPost, "/v1/tasks/review/review", `{"action":"approve","reason_code":"approved"}`
		}, "usr_op", dispatcherWrite},
		{"reviewTask agent question", func(h *participationHarness, committed bool) (string, string, string, string) {
			h.task("question", func(task *core.Task) { task.State, task.GateKind = core.TaskAwaiting, core.GateKindJobFailure })
			h.server.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, _ core.Intervention) error {
				if !committed {
					return &core.ErrInvalidTransition{From: string(core.TaskAwaiting), Command: string(core.TaskInterventionRedirect)}
				}
				h.dispatcherCommit(ctx, task.ID)
				return &dispatch.InterventionCommittedError{Err: &core.ErrInvalidTransition{From: string(core.TaskAwaiting), Command: string(core.TaskInterventionRedirect)}}
			}
			return "question", http.MethodPost, "/v1/tasks/question/review", `{"action":"redirect","reason_code":"answered","comment":"Use the second option."}`
		}, "usr_op", dispatcherWrite},
	}
}

func (h *participationHarness) ensureCount(userID string) int {
	n := 0
	for _, op := range h.log.snapshot() {
		if strings.HasPrefix(op, "ensure ") && strings.HasSuffix(op, " "+userID) {
			n++
		}
	}
	return n
}

// TestCommitErrorsSubscribeBeforeRouting runs every trigger whose write can
// commit and then fail, with mail on and off. A committed write followed by
// an error subscribes the person before routing reads the task's
// subscriptions, keeps the write, and answers with the same status and body
// as the same error before any write. A failure before the commit attempts
// no subscription for any person. With mail off nothing is routed or read.
func TestCommitErrorsSubscribeBeforeRouting(t *testing.T) {
	for _, trigger := range commitErrorTriggers() {
		for _, mail := range []bool{true, false} {
			answers := map[bool]*httptest.ResponseRecorder{}
			for _, committed := range []bool{true, false} {
				var wrapped *commitErrorStore
				h := newParticipationHarness(t, mail, func(st store.Store) store.Store {
					wrapped = &commitErrorStore{crateBackend: st.(crateBackend)}
					return wrapped
				})
				wrapped.route = h.routeNested
				taskID, method, path, body := trigger.setup(h, committed)
				wrapped.mode = map[bool]string{true: "committed", false: "precommit"}[committed]
				response := h.do(participantToken, method, path, body)
				answers[committed] = response
				label := fmt.Sprintf("%s, mail=%v, committed=%v", trigger.name, mail, committed)
				if response.Code < 400 {
					t.Errorf("%s: status=%d, want the error's answer", label, response.Code)
				}
				if got := trigger.committedWrite(h, taskID); got != committed {
					t.Errorf("%s: stored write = %v", label, got)
				}
				ensured := h.ensureCount(trigger.subscriber)
				switch {
				case !committed:
					// A failure before the commit attempts no subscription
					// for anyone: not the subscriber the commit would have
					// recorded, and not the acting person either.
					if ensures := slices.DeleteFunc(h.log.snapshot(), func(op string) bool { return !strings.HasPrefix(op, "ensure ") }); len(ensures) != 0 {
						t.Errorf("%s: a failure before the commit attempted subscriptions %v", label, ensures)
					}
				case h.state(taskID, trigger.subscriber) != store.TaskSubscriptionSubscribed || ensured == 0:
					t.Errorf("%s: the committed write did not subscribe %s", label, trigger.subscriber)
				case !mail:
					if h.jobs.count() != 0 || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") }) {
						t.Errorf("%s: mail off routed or read subscriptions", label)
					}
				default:
					if !h.ensuredBeforeListed(taskID, trigger.subscriber) || h.emailedTo(taskID, trigger.subscriber) != 1 {
						t.Errorf("%s: routing read the task before the subscription: %v", label, h.log.snapshot())
					}
				}
			}
			if answers[true].Code != answers[false].Code || answers[true].Body.String() != answers[false].Body.String() {
				t.Errorf("%s, mail=%v: committed answer %d %q differs from the plain error's %d %q", trigger.name, mail,
					answers[true].Code, answers[true].Body, answers[false].Code, answers[false].Body)
			}
		}
	}
}

// A failed subscription write on a committed-error path is logged and
// leaves the act's own error answer unchanged (DEC-163(4)).
func TestCommitErrorSubscriptionFailureKeepsTheAnswer(t *testing.T) {
	trigger := commitErrorTriggers()[0]
	answers := map[bool]*httptest.ResponseRecorder{}
	for _, failing := range []bool{false, true} {
		var wrapped *commitErrorStore
		h := newParticipationHarness(t, true, func(st store.Store) store.Store {
			wrapped = &commitErrorStore{crateBackend: st.(crateBackend)}
			return wrapped
		})
		_, method, path, body := trigger.setup(h, true)
		wrapped.mode = "committed"
		if failing {
			h.log.ensureErr = errors.New("subscription write failed")
		}
		answers[failing] = h.do(participantToken, method, path, body)
		if failing && !slices.Contains(*h.logs, "task subscription not recorded: the write failed. workspace=%s task=%s error=%q") {
			t.Fatal("the failed subscription write was not logged")
		}
	}
	if answers[true].Code != answers[false].Code || answers[true].Body.String() != answers[false].Body.String() {
		t.Fatalf("a failed subscription write changed the answer")
	}
}

// approvalFailureStore is the dispatcher's store for the real approval
// callback: it grants operate_gates to every person, and once armed it fails
// the approval evaluation's risk rating read. armAfterRecord arms it only
// after RecordTaskApproval stored a new approval, so the failure follows the
// commit; armed from the start, the failure precedes any approval.
type approvalFailureStore struct {
	store.Store
	mu             sync.Mutex
	armed          bool
	armAfterRecord bool
}

func (s *approvalFailureStore) RecordTaskApproval(ctx context.Context, approval core.TaskApproval) (core.TaskApproval, bool, error) {
	recorded, created, err := s.Store.RecordTaskApproval(ctx, approval)
	if err == nil && created && s.armAfterRecord {
		s.mu.Lock()
		s.armed = true
		s.mu.Unlock()
	}
	return recorded, created, err
}

func (s *approvalFailureStore) ListRiskRatingsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.RiskRating, error) {
	s.mu.Lock()
	armed := s.armed
	s.mu.Unlock()
	if armed {
		return nil, errReadAfterCommit
	}
	return s.Store.ListRiskRatingsForTasks(ctx, taskIDs)
}

func (s *approvalFailureStore) AuthorizeWorkspace(_ context.Context, userID, _ string, capability core.Capability) (bool, error) {
	return userID != "" && capability == core.CapabilityOperateGates, nil
}

func (s *approvalFailureStore) AuthorizeWorkspaceUsers(ctx context.Context, userIDs []string, workspaceID string, capability core.Capability) (map[string]bool, error) {
	out := make(map[string]bool, len(userIDs))
	for _, userID := range userIDs {
		out[userID], _ = s.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
	}
	return out, nil
}

// enforcingGateTask creates an enforcing task at the merge gate whose rated
// tier requires two human approvals, with a settled review round and an open
// pull request at its reviewed head, and the real dispatcher whose
// approval callback the server serves.
func (h *participationHarness) enforcingGateTask(id string, failures *approvalFailureStore) *dispatch.Dispatcher {
	h.t.Helper()
	const head = "reviewed-head"
	policy := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
	h.task(id, func(task *core.Task) {
		task.NextStage, task.ReviewedHeadSHA, task.SetupContract.Risk = core.StageReview, head, &policy
	})
	_, _, err := h.st.RecordRiskRating(h.ctx, core.RiskRating{TaskID: id, Key: core.PathRiskKey(head), Source: core.RiskSourcePathRule, Tier: riskpolicy.TierMedium,
		HeadSHA: head, BaseSHA: "base", DeclarationState: riskpolicy.DeclarationPresent, Reason: "path rule", HumanApprovals: 2})
	requireOKHTTP(h.t, err)
	_, err = taskops.New(h.st).Perform(h.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	requireOKHTTP(h.t, err)
	requireOKHTTP(h.t, h.st.AppendEvent(h.ctx, core.Event{TaskID: id, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/api", "number": 7, "head_sha": head})}))
	seat := id + "-review-1-seat-1"
	requireOKHTTP(h.t, h.st.CreateJob(h.ctx, core.Job{ID: seat, TaskID: id, Stage: core.StageReview, State: core.JobDone}))
	requireOKHTTP(h.t, storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: seat, TaskID: id, JobID: seat, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1, HeadSHA: head}))
	reviews := []map[string]any{
		{"review_work_order_id": seat, "verdict": "approve", "review_round": 1, "review_seat": 1, "reviewed_commit_sha": head},
		{"review_work_order_id": id + "-review-1-seat-2", "verdict": "approve", "review_round": 1, "review_seat": 2, "reviewed_commit_sha": head},
	}
	requireOKHTTP(h.t, h.st.AppendEvent(h.ctx, core.Event{TaskID: id, Kind: "review.round_completed", Payload: core.JSONPayload(map[string]any{
		"review_round": 1, "verdict": "approve", "reason_code": "approved", "approved_head_sha": head, "reviews": reviews})}))
	failures.Store = h.st
	d := dispatch.New(failures, &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", GitHub: "acme/api", Base: "main"}}}, nil)
	d.PublishPolicyStatus = func(context.Context, githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
		return githubtrigger.PolicyStatusResult{Written: true}, nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 7, State: "open", Mergeable: "MERGEABLE", HeadSHA: head, HeadRef: "conveyor/task-" + id}, nil
	}
	h.server.OnRecordApproval = d.RecordApproval
	return d
}

// The real dispatcher callback records the approval, then its evaluation
// fails: the approval row and event stay, the route answers the failure as
// before, and the person is subscribed. A failure before the approval is
// recorded stores no approval and attempts no subscription (proposal B;
// component-operator-notifications invariant 17).
func TestRecordedApprovalWithFailedEvaluationSubscribes(t *testing.T) {
	for _, mail := range []bool{true, false} {
		answers := map[bool]*httptest.ResponseRecorder{}
		for _, afterRecord := range []bool{true, false} {
			h := newParticipationHarness(t, mail)
			failures := &approvalFailureStore{armAfterRecord: afterRecord, armed: !afterRecord}
			h.enforcingGateTask("approval", failures)
			response := h.do(participantToken, http.MethodPost, "/v1/tasks/approval/approvals", `{"head_sha":"reviewed-head"}`)
			answers[afterRecord] = response
			approvals, err := h.st.ListTaskApprovals(h.ctx, "approval")
			requireOKHTTP(t, err)
			label := fmt.Sprintf("mail=%v, after record=%v", mail, afterRecord)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("%s: status=%d body=%s, want the evaluation failure's 500", label, response.Code, response.Body)
			}
			if afterRecord {
				if len(approvals) != 1 || approvals[0].UserID != "usr_op" || h.eventCount("approval", "risk.approval_recorded") != 1 {
					t.Fatalf("%s: approvals=%+v events=%d, want the committed approval and its event", label, approvals, h.eventCount("approval", "risk.approval_recorded"))
				}
				if h.ensureCount("usr_op") == 0 || h.state("approval", "usr_op") != store.TaskSubscriptionSubscribed {
					t.Fatalf("%s: the committed approval did not subscribe the person", label)
				}
				continue
			}
			if len(approvals) != 0 || h.ensureCount("usr_op") != 0 {
				t.Fatalf("%s: a failure before the approval stored %d approvals or attempted a subscription", label, len(approvals))
			}
		}
		if answers[true].Body.String() != answers[false].Body.String() {
			t.Fatalf("mail=%v: the committed approval's answer %q differs from the plain failure's %q", mail, answers[true].Body, answers[false].Body)
		}
	}
}

// countingTasks counts the task state reads of the notification watch.
type countingTasks struct {
	mu    sync.Mutex
	reads int
	read  notifications.TaskStateReader
}

func (c *countingTasks) Read(ctx context.Context, taskID string, now time.Time) (notifications.TaskState, error) {
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	return c.read(ctx, taskID, now)
}

func (c *countingTasks) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// An assignment that opens a stall and whose read after the commit fails is
// still evaluated by the daemon's installed watch (Router.WatchTasks) through
// Plane.SetAssignee: the assignee's subscription is recorded first, then the
// stall routes to the subscribed assignee, and the caller still receives the
// read error's answer. With mail off the watch reads nothing. A failure
// before the commit evaluates nothing (plan v3, "keep successful commit
// records even if a later read or callback fails"; component-operator-
// notifications invariants 13 and 17; review round 2).
func TestCommittedAssignmentWithAFailedReadIsEvaluatedByTheWatch(t *testing.T) {
	for _, mail := range []bool{true, false} {
		answers := map[bool]*httptest.ResponseRecorder{}
		for _, committed := range []bool{true, false} {
			label := fmt.Sprintf("mail=%v, committed=%v", mail, committed)
			var wrapped *commitErrorStore
			h := newParticipationHarness(t, mail, func(st store.Store) store.Store {
				wrapped = &commitErrorStore{crateBackend: st.(crateBackend)}
				return wrapped
			})
			// An unassigned task with a queued implementation order that the
			// live claimant "usr_op" can claim. Assigning it to "usr_peer",
			// who is not a live claimant, opens a stall.
			now := time.Now().UTC()
			h.task("stall", nil)
			orderID := "stall-implement-1"
			requireOKHTTP(t, h.st.CreateJob(h.ctx, core.Job{ID: orderID, TaskID: "stall", Stage: core.StageImplement, State: core.JobPending}))
			requireOKHTTP(t, storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: orderID, TaskID: "stall", JobID: orderID, Stage: core.StageImplement,
				State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}))
			view := &nextaction.ClaimantView{UserIDs: []string{"usr_op"}}
			tasks := &countingTasks{read: notifications.StoreTaskStatesWith(h.st, func(context.Context) store.NextActionOptions {
				return store.NextActionOptions{LiveClaimants: view}
			})}
			h.server.Notifier.Tasks = tasks.Read
			taskops.InstallWatch(h.server.Notifier.WatchTasks)
			wrapped.mode = map[bool]string{true: "committed", false: "precommit"}[committed]
			response := h.do(participantToken, http.MethodPut, "/v1/tasks/stall/assignee", `{"assignee_user_id":"usr_peer"}`)
			taskops.InstallWatch(nil)
			answers[committed] = response
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("%s: status=%d body=%s, want the read error's 500", label, response.Code, response.Body)
			}
			stalled := 0
			h.jobs.mu.Lock()
			for _, job := range h.jobs.jobs {
				if strings.Contains(job.key, ":task:stall:stalled:stall-"+orderID+"-event-") && strings.HasSuffix(job.key, ":usr_peer") {
					stalled++
				}
			}
			h.jobs.mu.Unlock()
			switch {
			case !committed:
				// Only the stall comparison's read before the write runs.
				if stalled != 0 || h.ensureCount("usr_peer") != 0 || (mail && tasks.count() != 1) || (!mail && tasks.count() != 0) {
					t.Fatalf("%s: a failure before the commit was evaluated: emails=%d reads=%d", label, stalled, tasks.count())
				}
			case !mail:
				if h.state("stall", "usr_peer") != store.TaskSubscriptionSubscribed || tasks.count() != 0 || h.jobs.count() != 0 ||
					slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") }) {
					t.Fatalf("%s: mail off read or routed (reads=%d), or did not subscribe the assignee", label, tasks.count())
				}
			default:
				if stalled != 1 || !h.ensuredBeforeListed("stall", "usr_peer") || tasks.count() != 2 {
					t.Fatalf("%s: the committed assignment's stall was not routed after the subscription: emails=%d reads=%d ops=%v", label, stalled, tasks.count(), h.log.snapshot())
				}
			}
		}
		if answers[true].Body.String() != answers[false].Body.String() {
			t.Fatalf("mail=%v: the committed answer %q differs from the plain error's %q", mail, answers[true].Body, answers[false].Body)
		}
	}
}

// An assignment that commits, then is cleared or reassigned by a concurrent
// request before this request's read, still subscribes the assignee it
// committed, replacing that person's opt-out, before routing reads the
// task. The answer is the task as the read found it (review round 3,
// finding 1; component-operator-notifications invariant 17;
// req-operator-notifications AC-5.3).
func TestCommittedAssigneeIsSubscribedWhenAConcurrentWriteLandsFirst(t *testing.T) {
	for _, mode := range []string{"interleave-clear", "interleave-reassign"} {
		for _, mail := range []bool{true, false} {
			label := fmt.Sprintf("%s, mail=%v", mode, mail)
			var wrapped *commitErrorStore
			h := newParticipationHarness(t, mail, func(st store.Store) store.Store {
				wrapped = &commitErrorStore{crateBackend: st.(crateBackend)}
				return wrapped
			})
			wrapped.route = h.routeNested
			h.task("assign", nil)
			h.setState("assign", "usr_peer", store.TaskSubscriptionUnsubscribed)
			wrapped.mode = mode
			response := h.do(participantToken, http.MethodPut, "/v1/tasks/assign/assignee", `{"assignee_user_id":"usr_peer"}`)
			var answered core.Task
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &answered) != nil {
				t.Fatalf("%s: status=%d body=%s", label, response.Code, response.Body)
			}
			wantAnswer := map[string]string{"interleave-clear": "", "interleave-reassign": "usr_op"}[mode]
			gotAnswer := ""
			if answered.Assignee != nil {
				gotAnswer = answered.Assignee.UserID
			}
			if gotAnswer != wantAnswer {
				t.Fatalf("%s: answered assignee %q, want the read's %q", label, gotAnswer, wantAnswer)
			}
			if h.state("assign", "usr_peer") != store.TaskSubscriptionSubscribed {
				t.Fatalf("%s: the committed assignee was not subscribed over the opt-out", label)
			}
			if mail {
				if !h.ensuredBeforeListed("assign", "usr_peer") || h.emailedTo("assign", "usr_peer") != 1 {
					t.Fatalf("%s: routing read the task before the subscription: %v", label, h.log.snapshot())
				}
			} else if h.jobs.count() != 0 || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") }) {
				t.Fatalf("%s: mail off routed or read subscriptions", label)
			}
		}
	}
}

// conflictBindingStore is the dispatcher's store for a conflict fix on a
// standing episode: once the approval binding commits it routes a nested
// occurrence and fails the job list that follows. The precommit control
// fails the same read with no binding before it.
type conflictBindingStore struct {
	store.Store
	mu     sync.Mutex
	armed  bool
	always bool
	route  func(ctx context.Context, taskID string)
}

func (s *conflictBindingStore) BindTaskApproval(ctx context.Context, id, head string) error {
	if err := s.Store.BindTaskApproval(ctx, id, head); err != nil {
		return err
	}
	s.mu.Lock()
	s.armed = true
	s.mu.Unlock()
	s.route(ctx, id)
	return nil
}

func (s *conflictBindingStore) ListJobs(ctx context.Context, taskID string) ([]core.Job, error) {
	s.mu.Lock()
	failing := s.armed || s.always
	s.mu.Unlock()
	if failing {
		return nil, errReadAfterCommit
	}
	return s.Store.ListJobs(ctx, taskID)
}

// The operator's conflict fix on a standing episode appends no blocked
// event, binds the approved head, and then fails a later read: the real
// dispatcher reports that commit, the binding stays, and the person is
// subscribed before routing is released, with the same answer as the same
// failure with no binding before it. With the head already bound, nothing
// commits, so nothing is subscribed (review round 3, finding 2;
// component-operator-notifications invariant 17).
func TestConflictFixRetryOnAStandingEpisodeCarriesItsBinding(t *testing.T) {
	for _, mail := range []bool{true, false} {
		answers := map[bool]*httptest.ResponseRecorder{}
		for _, binds := range []bool{true, false} {
			label := fmt.Sprintf("mail=%v, binds=%v", mail, binds)
			h := newParticipationHarness(t, mail)
			h.task("conflict", func(task *core.Task) {
				task.State, task.ReviewedHeadSHA = core.TaskApproved, "reviewed-head"
				if !binds {
					task.ApprovedHeadSHA = "reviewed-head"
				}
			})
			// The episode already stands for these heads.
			requireOKHTTP(t, h.st.AppendEvent(h.ctx, core.Event{TaskID: "conflict", Kind: "merge.blocked", Payload: core.JSONPayload(map[string]any{
				"workspace": "alpha", "task_id": "conflict", "reason_code": "merge-conflict", "approved_head": "reviewed-head", "new_head": "conflicting-head"})}))
			failures := &conflictBindingStore{Store: h.st, always: !binds, route: h.routeNested}
			d := dispatch.New(failures, &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "api", GitHub: "acme/api", Base: "main"}}}, nil)
			d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
				return githubtrigger.PullRequest{Number: 9, State: "open", Mergeable: "CONFLICTING", HeadSHA: "conflicting-head"}, nil
			}
			h.server.OnConflictFix = d.DispatchConflictFix
			response := h.do(participantToken, http.MethodPost, "/v1/tasks/conflict/merge-conflict-fix", "")
			answers[binds] = response
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("%s: status=%d body=%s, want the read failure's 500", label, response.Code, response.Body)
			}
			task, err := h.st.GetTask(h.ctx, "conflict")
			requireOKHTTP(t, err)
			if task.ApprovedHeadSHA != "reviewed-head" || h.eventCount("conflict", "merge.blocked") != 1 {
				t.Fatalf("%s: approved head %q, blocked events %d", label, task.ApprovedHeadSHA, h.eventCount("conflict", "merge.blocked"))
			}
			switch {
			case !binds:
				if h.ensureCount("usr_op") != 0 {
					t.Fatalf("%s: a failure with no commit subscribed the person", label)
				}
			case h.state("conflict", "usr_op") != store.TaskSubscriptionSubscribed:
				t.Fatalf("%s: the committed binding did not subscribe the person", label)
			case mail && (!h.ensuredBeforeListed("conflict", "usr_op") || h.emailedTo("conflict", "usr_op") != 1):
				t.Fatalf("%s: routing read the task before the subscription: %v", label, h.log.snapshot())
			case !mail && (h.jobs.count() != 0 || slices.ContainsFunc(h.log.snapshot(), func(op string) bool { return strings.HasPrefix(op, "list ") })):
				t.Fatalf("%s: mail off routed or read subscriptions", label)
			}
		}
		if answers[true].Body.String() != answers[false].Body.String() {
			t.Fatalf("mail=%v: the committed answer %q differs from the plain failure's %q", mail, answers[true].Body, answers[false].Body)
		}
	}
}

// installForumRouting replaces the Forum harness's recording hook with the
// operator notification router, as the daemon wires it
// (cmd/conveyord installForumNotifications).
func installForumRouting(h *forumHarness, mail bool) *hookRecorder {
	router, recorder := hookNotifier(h.st)
	router.ForumSubscriptions = h.st
	router.MailEnabled = mail
	h.server.Forum.AfterForumPost = func(ctx context.Context, post forum.CommittedPost) {
		router.AfterForumPost(ctx, notifications.ForumPost{
			Kind: post.Kind, WorkspaceID: post.WorkspaceID, ThreadID: post.ThreadID, CommentID: post.CommentID,
			ThreadTitle: post.ThreadTitle, Actor: post.Actor, Author: post.Author, MentionedUserIDs: post.MentionedUserIDs,
		})
	}
	return recorder
}

// forumEntries counts the pending forum digest entries of one person whose
// source names part.
func forumEntries(t *testing.T, h *forumHarness, userID, part string) int {
	t.Helper()
	entries, err := h.st.ListDueNotificationDigestEntries(h.system, userID, time.Now().Add(48*time.Hour))
	if err != nil {
		t.Fatal("digest read failed")
	}
	n := 0
	for _, entry := range entries {
		if entry.Category == notifications.CategoryForum && strings.Contains(entry.SourceEventKey, part) {
			n++
		}
	}
	return n
}

// TestNotificationHookForumPostsOverREST drives Forum posts through the REST
// routes with the router installed (req-operator-notifications AC-6.1,
// AC-6.2; component-operator-notifications v5 invariants 18 and 19): the
// author and the mentioned person are subscribed, a new thread notifies
// only its mention, a comment notifies subscribers and mentions once each
// and never its author, a stored opt-out holds against later posts but not
// against a mention, a Companion post notifies its subscribed owner and
// writes no row for the connection, and no post creates a task.
func TestNotificationHookForumPostsOverREST(t *testing.T) {
	h := newForumHarness(t)
	installForumRouting(h, true)
	viewer, operator := h.users[core.WorkspaceRoleViewer], h.users[core.WorkspaceRoleOperator]
	executor, contributor := h.users[core.WorkspaceRoleExecutor], h.users[core.WorkspaceRoleContributor]
	thread := h.thread(h.tokens[core.WorkspaceRoleExecutor], "Release plan", "Please look, @"+viewer)
	threadID := thread["id"].(string)
	state := func(token string) string {
		return h.want(http.StatusOK, token, http.MethodGet, forumSubscriptionPath("alpha", threadID), "")["state"].(string)
	}
	if state(h.tokens[core.WorkspaceRoleExecutor]) != "subscribed" || state(h.tokens[core.WorkspaceRoleViewer]) != "subscribed" || state(h.operator()) != "unsubscribed" {
		t.Fatal("the author or the mentioned person is not subscribed, or another person is")
	}
	if forumEntries(t, h, viewer, "forum.thread_created") != 1 || forumEntries(t, h, operator, "forum.thread_created") != 0 || forumEntries(t, h, executor, "forum.thread_created") != 0 {
		t.Fatal("a new thread notified someone other than its mention")
	}

	h.want(http.StatusOK, h.operator(), http.MethodPut, forumSubscriptionPath("alpha", threadID), `{"state":"subscribed"}`)
	first := h.comment(h.tokens[core.WorkspaceRoleContributor], threadID, map[string]any{"body": "Done, @" + viewer})
	key := "forum.comment_created:" + first["id"].(string)
	for user, want := range map[string]int{viewer: 1, operator: 1, executor: 1, contributor: 0} {
		if got := forumEntries(t, h, user, key); got != want {
			t.Fatalf("a comment: entries = %d, want %d", got, want)
		}
	}

	// An opt-out holds against a plain comment, a mention still notifies,
	// and the mention keeps the opt-out.
	h.want(http.StatusOK, h.tokens[core.WorkspaceRoleViewer], http.MethodPut, forumSubscriptionPath("alpha", threadID), `{"state":"unsubscribed"}`)
	plain := h.comment(h.tokens[core.WorkspaceRoleContributor], threadID, map[string]any{"body": "One more"})
	if forumEntries(t, h, viewer, "forum.comment_created:"+plain["id"].(string)) != 0 {
		t.Fatal("an unsubscribed person got a plain comment")
	}
	mention := h.comment(h.tokens[core.WorkspaceRoleContributor], threadID, map[string]any{"body": "Again @" + viewer})
	if forumEntries(t, h, viewer, "forum.comment_created:"+mention["id"].(string)) != 1 || state(h.tokens[core.WorkspaceRoleViewer]) != "unsubscribed" {
		t.Fatal("a mention of an unsubscribed person did not notify once, or changed the opt-out")
	}

	// A Companion post: its owner, the operator, is subscribed and is
	// notified like any member, and no row names the connection.
	companion := h.want(http.StatusCreated, h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"Agent note","agent_handle":"scout"}`)
	if forumEntries(t, h, operator, "forum.comment_created:"+companion["id"].(string)) != 1 {
		t.Fatal("a Companion post did not notify its subscribed owner")
	}
	rows, err := h.st.ListForumThreadSubscriptions(h.system, "alpha", threadID)
	if err != nil {
		t.Fatal("subscription read failed")
	}
	for _, row := range rows {
		if row.UserID == h.companionID || row.UserID == "scout" {
			t.Fatal("a row names the Companion connection or its handle")
		}
	}

	tasks, err := h.st.ListTasks(store.WithWorkspace(h.system, "alpha"))
	if err != nil || len(tasks) != 0 {
		t.Fatalf("Forum posts created %d tasks", len(tasks))
	}
}

// TestNotificationHookForumMailDisabled proves that the automatic Forum
// subscriptions record over REST with mail disabled, and that no digest
// entry or job is written (invariants 11 and 18; AC-2.4).
func TestNotificationHookForumMailDisabled(t *testing.T) {
	h := newForumHarness(t)
	recorder := installForumRouting(h, false)
	viewer := h.users[core.WorkspaceRoleViewer]
	threadID := h.thread(h.tokens[core.WorkspaceRoleExecutor], "Quiet", "Hello @"+viewer)["id"].(string)
	h.comment(h.tokens[core.WorkspaceRoleContributor], threadID, map[string]any{"body": "Reply"})
	for role, want := range map[core.WorkspaceRole]string{core.WorkspaceRoleExecutor: "subscribed", core.WorkspaceRoleViewer: "subscribed", core.WorkspaceRoleContributor: "subscribed", core.WorkspaceRoleOperator: "unsubscribed"} {
		if got := h.want(http.StatusOK, h.tokens[role], http.MethodGet, forumSubscriptionPath("alpha", threadID), "")["state"]; got != want {
			t.Fatalf("%s: state = %v, want %s", role, got, want)
		}
	}
	if recorder.count() != 0 || forumEntries(t, h, viewer, "forum.") != 0 {
		t.Fatal("mail disabled: a job or a digest entry was written")
	}
}
