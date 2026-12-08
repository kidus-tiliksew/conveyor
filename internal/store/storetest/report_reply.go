package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runFeedbackReportReplyMessages holds every backend to the stored reply
// message and to every read and act of a report with no environment: the
// write and everything it stores, a revoked and an unknown link, the limit of
// 50 with the room an act makes and a replaced link, two writes at once at
// 49, every act of invariants 17 and 18 on a reply message with its events,
// the list filters, the crate count, the Inbox, the read by fix task, the fix
// check, and the activity signature (component-feedback-reports v9
// invariants 17 to 23 and 34 to 37; component-reply-links v2 invariants 5,
// 8, 11, and 13; feature-production-feedback-people PE-3;
// req-production-feedback AC-9.3). Each case starts from a fresh workspace.
func runFeedbackReportReplyMessages(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, Fixture)
	}{
		{"WriteStoresReportLinkAndEvent", runReplyMessageWrite},
		{"RefusalsStoreNothing", runReplyMessageRefusals},
		{"LimitOfFiftyAndTheRoomAnActMakes", runReplyMessageLimit},
		{"LimitFollowsTheCrateAcrossAReplacedLink", runReplyMessageLimitScope},
		{"TwoWritesAtOnceAtFortyNine", runReplyMessageConcurrentLimit},
		{"EveryActOnAReplyMessage", runReplyMessageActs},
		{"ListFiltersWithAndWithoutEnvironment", runReplyMessageListFilters},
		{"CrateCountAndInbox", runReplyMessageCrateCountAndInbox},
		{"ReadByFixTask", runReplyMessageFixTaskRead},
		{"NoFixCheckAndActivitySignature", runReplyMessageFixCheckAndSignature},
		{"WorkspaceIsolation", runReplyMessageIsolation},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			if x.WorkspaceEvents == nil {
				t.Fatal("conformance fixture must provide WorkspaceEvents for the reply message cases")
			}
			c.run(t, x)
		})
	}
}

// replyFixture is one crate with an active reply link.
type replyFixture struct {
	t     *testing.T
	x     Fixture
	crate store.Crate
	link  store.IssuedReplyLink
}

func newReplyFixture(t *testing.T, x Fixture) *replyFixture {
	t.Helper()
	crate := replyLinkCrate(t, x)
	link, err := replyLinks(t, x).CreateReplyLink(replyLinkUser(x, "creator"), crate.ID)
	requireOK(t, err)
	return &replyFixture{t: t, x: x, crate: crate, link: link}
}

// replace creates the crate's next link, which revokes the current one.
func (f *replyFixture) replace() {
	f.t.Helper()
	link, err := replyLinks(f.t, f.x).CreateReplyLink(replyLinkUser(f.x, "creator"), f.crate.ID)
	requireOK(f.t, err)
	f.link = link
}

func (f *replyFixture) message(text string, arrival time.Duration) store.ReplyMessage {
	return store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageProblem, Text: text, ArrivedAt: feedbackTime(arrival)}
}

func (f *replyFixture) send(text string, arrival time.Duration) store.FeedbackReport {
	f.t.Helper()
	report, err := f.x.Backend.RecordReplyMessage(f.x.Context, f.message(text, arrival))
	requireOK(f.t, err)
	return report
}

// fill stores count messages through the current link.
func (f *replyFixture) fill(count int) []store.FeedbackReport {
	f.t.Helper()
	reports := make([]store.FeedbackReport, 0, count)
	for i := range count {
		reports = append(reports, f.send(fmt.Sprintf("Message %d", i), time.Duration(i)*time.Second))
	}
	return reports
}

// replyState renders every report record, every link of every report, and
// every report event of the workspace, so a refused write can be proven to
// store nothing.
func replyState(t *testing.T, x Fixture) string {
	t.Helper()
	ids := []string{}
	for _, state := range []string{store.FeedbackReportOpen, store.FeedbackReportClosed} {
		page, err := x.Backend.ListFeedbackReports(x.Context, store.FeedbackReportQuery{State: state, Limit: store.MaxFeedbackReportQueryLimit})
		requireOK(t, err)
		for _, report := range page.Reports {
			ids = append(ids, report.ID)
		}
	}
	reports, details, err := x.Backend.ReadFeedbackReports(x.Context, ids)
	requireOK(t, err)
	details.ReadAt = time.Time{}
	raw, err := json.Marshal([]any{reports, details.Links, reportEvents(t, x)})
	requireOK(t, err)
	return string(raw)
}

func requireReplyPayload(t *testing.T, event core.Event, want map[string]string) {
	t.Helper()
	var payload map[string]string
	requireOK(t, json.Unmarshal(event.Payload, &payload))
	if !reflect.DeepEqual(payload, want) {
		t.Fatalf("%s payload=%v, want exactly %v", event.Kind, payload, want)
	}
	if strings.Contains(string(event.Payload), "environment_id") {
		t.Fatalf("%s payload names an environment: %s", event.Kind, event.Payload)
	}
}

func runReplyMessageWrite(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	secret := "The export fails with token ghp_0123456789abcdefghij0123456789abcdefghij"
	redacted, stats := redact.New(nil).Redact(secret)
	if redacted == secret {
		t.Fatal("the fixture secret is not one the redactor removes")
	}
	arrival := feedbackTime(time.Minute)
	report, err := x.Backend.RecordReplyMessage(x.Context, store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageRequest, Text: secret, ArrivedAt: arrival})
	requireOK(t, err)
	at := store.EnvironmentTime(arrival)
	stored, details, err := x.Backend.ReadFeedbackReport(x.Context, report.ID)
	requireOK(t, err)
	if stored.ID != report.ID || stored.EnvironmentID != "" || stored.Kind != store.FeedbackReportMessage || stored.MessageType != store.ReplyMessageRequest ||
		stored.Summary != redacted || stored.SummaryRedactions != stats || stored.Key != stored.ID || stored.Count != 1 ||
		!stored.FirstSeen.Equal(at) || !stored.LastSeen.Equal(at) || !stored.FirstEntrySeen.Equal(at) || !stored.CreatedAt.Equal(at) ||
		stored.State != store.FeedbackReportOpen || !stored.InInbox || stored.LinkingEndedAt == nil || !stored.LinkingEndedAt.Equal(at) ||
		stored.Origin != (store.FeedbackReportOrigin{Source: store.FeedbackSourceReplyLink, Label: f.link.ID, Actor: store.SystemActor().ID}) ||
		stored.Service != "" || stored.File != "" || stored.Line != 0 || stored.First != (store.FeedbackReportVersion{}) || stored.Latest != (store.FeedbackReportVersion{}) ||
		stored.FixTaskID != "" || stored.ClosedAt != nil || stored.ReopenedAt != nil || stored.CameBackAt != nil || !stored.IsReplyMessage() {
		t.Fatalf("stored reply message = %+v", stored)
	}
	if !jsonEqual(t, stored, report) {
		t.Fatalf("the write answered %+v, the read %+v", report, stored)
	}
	links := details.Links[report.ID]
	if len(links) != 1 {
		t.Fatalf("links = %+v, want one link to the crate", links)
	}
	link := links[0]
	if link.ID != store.FeedbackReportLinkID(report.ID, 1) || link.CrateID != f.crate.ID || link.TaskID != "" || link.State != store.FeedbackReportLinkConfirmed ||
		len(link.Evidence) != 0 || link.CreatedBy != store.SystemActor().ID || link.ConfirmedBy != store.SystemActor().ID ||
		link.ConfirmedAt == nil || !link.ConfirmedAt.Equal(at) || !link.CreatedAt.Equal(at) || link.RemovedAt != nil {
		t.Fatalf("crate link = %+v", link)
	}
	if _, ok := details.Crates[f.crate.ID]; !ok || !store.FeedbackReportServed(link, details.Tasks, details.Crates) {
		t.Fatalf("the crate link is not served: %+v", details)
	}
	if reply := details.Replies[f.link.ID]; reply != (store.FeedbackReportReply{LinkID: f.link.ID, CrateID: f.crate.ID, CrateName: f.crate.Name}) {
		t.Fatalf("reply detail = %+v", reply)
	}
	if len(details.Environments) != 0 {
		t.Fatalf("a reply message read an environment: %+v", details.Environments)
	}
	events := reportEvents(t, x)
	if len(events) != 1 || events[0].Kind != store.FeedbackReportOpenedEvent || events[0].TaskID != "" || events[0].ActorID != store.SystemActor().ID {
		t.Fatalf("events = %+v, want one opened event by the system", events)
	}
	requireReplyPayload(t, events[0], map[string]string{"report_id": report.ID, "crate_id": f.crate.ID, "reply_link_id": f.link.ID})
	if strings.Contains(string(events[0].Payload), "ghp_") || strings.Contains(string(events[0].Payload), "export") {
		t.Fatalf("the event holds text of the message: %s", events[0].Payload)
	}
	// A message of 2,000 characters is stored whole; a watcher's entry keeps
	// its bound of 1,000.
	long := strings.Repeat("é", store.ReplyMessageSummaryMax)
	if stored := f.send(long, 2*time.Minute); stored.Summary != long {
		t.Fatalf("a message of 2,000 characters was stored as %d characters", len([]rune(stored.Summary)))
	}
	env := newFeedbackEnvironment(t, x, "Production", "watcher")
	entry := reportEntry("long")
	entry.Summary = strings.Repeat("w", 1001)
	if err := ingestErr(x.Backend.RecordFeedbackReports(x.Context, env.reportBatch(0, entry))); !errors.As(err, new(*store.FeedbackFieldError)) {
		t.Fatalf("a watcher entry of 1,001 characters = %v, want a field refusal", err)
	}
}

func runReplyMessageRefusals(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	before := replyState(t, x)
	for _, c := range []struct {
		name    string
		message store.ReplyMessage
		check   func(error) bool
	}{
		{"unknown link", store.ReplyMessage{LinkID: "reply_unknownlink0000", Type: store.ReplyMessageProblem, Text: "Hi", ArrivedAt: feedbackTime(0)}, func(err error) bool { return errors.Is(err, store.ErrNotFound) }},
		{"unknown type", store.ReplyMessage{LinkID: f.link.ID, Type: "question", Text: "Hi", ArrivedAt: feedbackTime(0)}, fieldError("type")},
		{"empty text", store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageProblem, Text: "", ArrivedAt: feedbackTime(0)}, fieldError("text")},
		{"text over 2,000 characters", store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageProblem, Text: strings.Repeat("a", store.ReplyMessageSummaryMax+1), ArrivedAt: feedbackTime(0)}, fieldError("text")},
		{"NUL character", store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageProblem, Text: "a\x00b", ArrivedAt: feedbackTime(0)}, fieldError("text")},
		{"no arrival", store.ReplyMessage{LinkID: f.link.ID, Type: store.ReplyMessageProblem, Text: "Hi"}, func(err error) bool { return err != nil }},
	} {
		if _, err := x.Backend.RecordReplyMessage(x.Context, c.message); err == nil || !c.check(err) {
			t.Fatalf("%s: err=%v", c.name, err)
		}
	}
	// A message without an actor is refused before any write.
	if _, err := x.Backend.RecordReplyMessage(store.WithWorkspace(t.Context(), x.Workspace), f.message("Hi", 0)); err == nil {
		t.Fatal("a message without an actor was stored")
	}
	// A revoked link stores nothing: revoked explicitly, replaced, or closed
	// with its crate.
	revoked := f.link
	_, err := replyLinks(t, x).RevokeReplyLink(replyLinkUser(x, "creator"), f.crate.ID)
	requireOK(t, err)
	if _, err := x.Backend.RecordReplyMessage(x.Context, store.ReplyMessage{LinkID: revoked.ID, Type: store.ReplyMessageProblem, Text: "Hi", ArrivedAt: feedbackTime(0)}); !errors.Is(err, store.ErrReplyLinkRevoked) {
		t.Fatalf("a revoked link = %v, want ErrReplyLinkRevoked", err)
	}
	f.replace()
	replaced := f.link
	f.replace()
	if _, err := x.Backend.RecordReplyMessage(x.Context, store.ReplyMessage{LinkID: replaced.ID, Type: store.ReplyMessageProblem, Text: "Hi", ArrivedAt: feedbackTime(0)}); !errors.Is(err, store.ErrReplyLinkRevoked) {
		t.Fatalf("a replaced link = %v, want ErrReplyLinkRevoked", err)
	}
	closed := store.CrateClosed
	_, err = x.Backend.UpdateCrate(replyLinkUser(x, "creator"), f.crate.ID, store.CratePatch{State: &closed})
	requireOK(t, err)
	if _, err := x.Backend.RecordReplyMessage(x.Context, f.message("Hi", 0)); !errors.Is(err, store.ErrReplyLinkRevoked) {
		t.Fatalf("the link of a closed crate = %v, want ErrReplyLinkRevoked", err)
	}
	if errors.Is(store.ErrReplyLinkRevoked, store.ErrReplyMessageLimit) || errors.Is(store.ErrReplyMessageLimit, store.ErrReplyLinkRevoked) {
		t.Fatal("the two refusals cannot be told apart")
	}
	if after := replyState(t, x); after != before {
		t.Fatalf("a refused message stored something:\nbefore %s\nafter  %s", before, after)
	}
}

func runReplyMessageLimit(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	stored := f.fill(store.MaxReplyMessagesInInbox)
	before := replyState(t, x)
	if _, err := x.Backend.RecordReplyMessage(x.Context, f.message("One too many", time.Hour)); !errors.Is(err, store.ErrReplyMessageLimit) {
		t.Fatalf("the 51st message = %v, want ErrReplyMessageLimit", err)
	}
	if after := replyState(t, x); after != before {
		t.Fatal("a message over the limit stored something")
	}
	// A person's act on a message takes it out of the Inbox and makes room
	// for one more (component-reply-links invariant 11).
	result, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: stored[0].ID, Reason: "Answered", At: feedbackTime(time.Hour)})
	requireOK(t, err)
	if !result.Changed || result.Report.InInbox {
		t.Fatalf("close = %+v", result)
	}
	f.send("Room again", time.Hour)
	if _, err := x.Backend.RecordReplyMessage(x.Context, f.message("Full again", time.Hour)); !errors.Is(err, store.ErrReplyMessageLimit) {
		t.Fatalf("the message after the room was used = %v, want ErrReplyMessageLimit", err)
	}
	// An act that keeps a message open also takes it out of the Inbox.
	task := mergedActTask(t, x, "")
	_, err = x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActLink, ReportID: stored[1].ID, TaskID: task.ID, At: feedbackTime(time.Hour)})
	requireOK(t, err)
	f.send("Room after a link", time.Hour)
	// A watcher's open reports count for no crate's limit, and a reopened
	// message counts again only when a report reopens it, which never
	// happens: a person's reopening takes no place in the Inbox.
	_, err = x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActReopen, ReportID: stored[0].ID, At: feedbackTime(2 * time.Hour)})
	requireOK(t, err)
	if _, err := x.Backend.RecordReplyMessage(x.Context, f.message("Still full", 2*time.Hour)); !errors.Is(err, store.ErrReplyMessageLimit) {
		t.Fatalf("after a person's reopening = %v, want ErrReplyMessageLimit", err)
	}
}

func runReplyMessageLimitScope(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	f.fill(store.MaxReplyMessagesInInbox - 1)
	// The messages of a replaced link count for the crate.
	f.replace()
	f.send("Through the new link", time.Hour)
	if _, err := x.Backend.RecordReplyMessage(x.Context, f.message("Over the limit", time.Hour)); !errors.Is(err, store.ErrReplyMessageLimit) {
		t.Fatalf("the crate's 51st message through a new link = %v, want ErrReplyMessageLimit", err)
	}
	// Another crate's link has its own limit.
	other := newReplyFixture(t, x)
	other.send("Another crate", time.Hour)
}

func runReplyMessageConcurrentLimit(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	f.fill(store.MaxReplyMessagesInInbox - 1)
	f.replace()
	// Two writes at once at 49, after the crate's link was replaced: the
	// count follows the crate, so exactly one is stored and the other is
	// refused by the limit.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = x.Backend.RecordReplyMessage(x.Context, f.message(fmt.Sprintf("At once %d", i), time.Hour))
		}()
	}
	close(start)
	wg.Wait()
	stored, limited := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			stored++
		case errors.Is(err, store.ErrReplyMessageLimit):
			limited++
		default:
			t.Fatalf("a write at once failed: %v", err)
		}
	}
	if stored != 1 || limited != 1 {
		t.Fatalf("two writes at 49 stored %d and refused %d, want one each", stored, limited)
	}
	page, err := x.Backend.ListInboxFeedbackReports(x.Context, true)
	requireOK(t, err)
	if page.Total != store.MaxReplyMessagesInInbox {
		t.Fatalf("Inbox holds %d reports, want %d", page.Total, store.MaxReplyMessagesInInbox)
	}
}

func runReplyMessageActs(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	report := f.send("The page is blank", 0)
	ctx := actContext(x)
	act := func(act store.FeedbackReportAct, kind string, extra map[string]any) store.FeedbackReportActResult {
		t.Helper()
		act.ReportID, act.At = report.ID, feedbackTime(time.Hour)
		result, err := x.Backend.RecordFeedbackReportAct(ctx, act)
		requireOK(t, err)
		if !result.Changed || result.Report.InInbox || result.Report.EnvironmentID != "" || !result.Report.IsReplyMessage() {
			t.Fatalf("%s = %+v", act.Kind, result)
		}
		if reply := result.Details.Replies[f.link.ID]; reply.CrateID != f.crate.ID || reply.CrateName != f.crate.Name {
			t.Fatalf("%s answer names reply %+v", act.Kind, result.Details.Replies)
		}
		want := map[string]any{"report_id": report.ID}
		for key, value := range extra {
			want[key] = value
		}
		requireActEvent(t, x, kind, want)
		return result
	}
	merged, cause, other := mergedActTask(t, x, ""), mergedActTask(t, x, ""), replyLinkCrate(t, x)
	act(store.FeedbackReportAct{Kind: store.FeedbackReportActLink, TaskID: merged.ID}, store.FeedbackReportLinkConfirmedEvent, map[string]any{"task_id": merged.ID})
	act(store.FeedbackReportAct{Kind: store.FeedbackReportActLink, CrateID: other.ID}, store.FeedbackReportLinkConfirmedEvent, map[string]any{"crate_id": other.ID})
	fix := openActTask(t, x)
	act(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, TaskID: fix.ID, CauseTaskIDs: []string{cause.ID}}, store.FeedbackReportFixTaskSetEvent,
		map[string]any{"task_id": fix.ID, "cause_task_ids": []string{cause.ID}})
	// Removing its link to the crate it came through keeps the report open,
	// and its reply still names that crate (component-feedback-reports
	// invariant 36).
	crateLink := store.FeedbackReportLinkID(report.ID, 1)
	result := act(store.FeedbackReportAct{Kind: store.FeedbackReportActRemoveLink, LinkID: crateLink}, store.FeedbackReportLinkRemovedEvent,
		map[string]any{"link_id": crateLink, "crate_id": f.crate.ID})
	if result.Report.State != store.FeedbackReportOpen {
		t.Fatalf("removal closed the report: %+v", result.Report)
	}
	for _, link := range result.Details.Links[report.ID] {
		if link.ID == crateLink && link.State != store.FeedbackReportLinkRemoved {
			t.Fatalf("crate link after removal = %+v", link)
		}
	}
	act(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, Reason: "Answered"}, store.FeedbackReportClosedEvent, nil)
	// A closed reply message refuses every act but reopening.
	if _, err := x.Backend.RecordFeedbackReportAct(ctx, store.FeedbackReportAct{Kind: store.FeedbackReportActLink, ReportID: report.ID, TaskID: merged.ID, At: feedbackTime(time.Hour)}); !errors.Is(err, store.ErrFeedbackReportClosed) {
		t.Fatalf("an act on a closed reply message = %v", err)
	}
	act(store.FeedbackReportAct{Kind: store.FeedbackReportActReopen}, store.FeedbackReportReopenedEvent, nil)
	// An act that changes nothing records nothing.
	before := replyState(t, x)
	unchanged, err := x.Backend.RecordFeedbackReportAct(ctx, store.FeedbackReportAct{Kind: store.FeedbackReportActLink, ReportID: report.ID, TaskID: merged.ID, At: feedbackTime(2 * time.Hour)})
	requireOK(t, err)
	if unchanged.Changed || replyState(t, x) != before {
		t.Fatal("an act that changed nothing on a reply message recorded something")
	}
	stored, details, err := x.Backend.ReadFeedbackReport(x.Context, report.ID)
	requireOK(t, err)
	if stored.FixTaskID != fix.ID || stored.Count != 1 || stored.EnvironmentID != "" || details.Replies[f.link.ID].CrateID != f.crate.ID {
		t.Fatalf("after the acts = %+v %+v", stored, details.Replies)
	}
	// After the crate's link is revoked, reply states it.
	_, err = replyLinks(t, x).RevokeReplyLink(replyLinkUser(x, "creator"), f.crate.ID)
	requireOK(t, err)
	_, details, err = x.Backend.ReadFeedbackReport(x.Context, report.ID)
	requireOK(t, err)
	if reply := details.Replies[f.link.ID]; !reply.Revoked || reply.CrateID != f.crate.ID {
		t.Fatalf("reply after the revoke = %+v", reply)
	}
}

func runReplyMessageListFilters(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	env := newFeedbackEnvironment(t, x, "Production", "watcher")
	env.sendReports(t, 0, reportEntry("crash"))
	watcher := env.reportByKey(t, "crash")
	// A watcher's report of kind message keeps its environment.
	message := reportEntry("note")
	message.Kind = store.FeedbackReportMessage
	env.sendReports(t, time.Second, message)
	watcherMessage := env.reportByKey(t, "note")
	if watcherMessage.EnvironmentID != env.id || watcherMessage.IsReplyMessage() || watcherMessage.MessageType != "" {
		t.Fatalf("a watcher's message = %+v", watcherMessage)
	}
	reply := f.send("Hello", 2*time.Second)
	list := func(query store.FeedbackReportQuery) []string {
		t.Helper()
		query.State, query.Limit = store.FeedbackReportOpen, 10
		page, err := x.Backend.ListFeedbackReports(x.Context, query)
		requireOK(t, err)
		ids := []string{}
		for _, report := range page.Reports {
			ids = append(ids, report.ID)
			if report.IsReplyMessage() {
				if _, ok := page.Details.Replies[report.ReplyLinkID()]; !ok {
					t.Fatalf("a listed reply message has no reply detail")
				}
			} else if _, ok := page.Details.Environments[report.EnvironmentID]; !ok {
				t.Fatalf("a listed watcher report has no environment")
			}
		}
		if page.Total != len(ids) {
			t.Fatalf("total %d for %d reports", page.Total, len(ids))
		}
		if _, ok := page.Details.Environments[""]; ok {
			t.Fatal("details hold an empty environment")
		}
		return ids
	}
	yes, no := store.FeedbackReportNoEnvironment(true), store.FeedbackReportNoEnvironment(false)
	for _, c := range []struct {
		name  string
		query store.FeedbackReportQuery
		want  []string
	}{
		{"all", store.FeedbackReportQuery{}, []string{reply.ID, watcherMessage.ID, watcher.ID}},
		{"no environment", store.FeedbackReportQuery{NoEnvironment: yes}, []string{reply.ID}},
		{"with an environment", store.FeedbackReportQuery{NoEnvironment: no}, []string{watcherMessage.ID, watcher.ID}},
		{"one environment", store.FeedbackReportQuery{EnvironmentID: env.id}, []string{watcherMessage.ID, watcher.ID}},
		{"one environment and false", store.FeedbackReportQuery{EnvironmentID: env.id, NoEnvironment: no}, []string{watcherMessage.ID, watcher.ID}},
		{"crate", store.FeedbackReportQuery{CrateID: f.crate.ID}, []string{reply.ID}},
		{"crate and no environment", store.FeedbackReportQuery{CrateID: f.crate.ID, NoEnvironment: yes}, []string{reply.ID}},
		{"crate and an environment", store.FeedbackReportQuery{CrateID: f.crate.ID, NoEnvironment: no}, []string{}},
		{"no crate", store.FeedbackReportQuery{NoCrate: true}, []string{watcherMessage.ID, watcher.ID}},
		{"no crate and no environment", store.FeedbackReportQuery{NoCrate: true, NoEnvironment: yes}, []string{}},
	} {
		if got := list(c.query); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if _, err := x.Backend.ListFeedbackReports(x.Context, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 10, EnvironmentID: env.id, NoEnvironment: yes}); !errors.Is(err, store.ErrFeedbackReportFilterConflict) {
		t.Fatalf("no_environment with environment_id = %v", err)
	}
	// The page and the count stay coherent across a mixed page.
	page, err := x.Backend.ListFeedbackReports(x.Context, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 1, Offset: 1})
	requireOK(t, err)
	if page.Total != 3 || len(page.Reports) != 1 || page.Reports[0].ID != watcherMessage.ID {
		t.Fatalf("second page = %+v", page)
	}
	// The reads by environment never return a reply message.
	for _, report := range env.reports(t) {
		if report.IsReplyMessage() {
			t.Fatal("an environment's reports hold a reply message")
		}
	}
	// A report with no environment keeps the watcher event payloads as they
	// were: the watcher's opened events name its environment.
	for _, event := range reportEvents(t, x) {
		var payload map[string]string
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if _, ok := payload["environment_id"]; ok == (payload["report_id"] == reply.ID) {
			t.Fatalf("event %s payload %v", event.Kind, payload)
		}
	}
}

func runReplyMessageCrateCountAndInbox(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	env := newFeedbackEnvironment(t, x, "Production", "watcher")
	env.sendReports(t, 0, reportEntry("crash"))
	watcher := env.reportByKey(t, "crash")
	_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActLink, ReportID: watcher.ID, CrateID: f.crate.ID, At: feedbackTime(time.Minute)})
	requireOK(t, err)
	reply := f.send("Hello", time.Second)
	counts, err := x.Backend.CountCrateOpenFeedbackReports(x.Context, f.crate.ID)
	requireOK(t, err)
	if !reflect.DeepEqual(counts, map[string]int{env.id: 1}) {
		t.Fatalf("crate counts = %v, want the watcher's environment alone", counts)
	}
	inbox, err := x.Backend.ListInboxFeedbackReports(x.Context, false)
	requireOK(t, err)
	if inbox.Total != 1 || len(inbox.Reports) != 1 || inbox.Reports[0].ID != reply.ID || inbox.Details.Replies[f.link.ID].CrateID != f.crate.ID {
		t.Fatalf("Inbox = %+v", inbox)
	}
	count, err := x.Backend.ListInboxFeedbackReports(x.Context, true)
	requireOK(t, err)
	if count.Total != 1 {
		t.Fatalf("Inbox count = %d", count.Total)
	}
}

func runReplyMessageFixTaskRead(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	env := newFeedbackEnvironment(t, x, "Production", "watcher")
	env.sendReports(t, 0, reportEntry("crash"))
	watcher := env.reportByKey(t, "crash")
	reply := f.send("Hello", time.Second)
	fix := openActTask(t, x)
	for _, id := range []string{watcher.ID, reply.ID} {
		_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: id, TaskID: fix.ID, At: feedbackTime(time.Minute)})
		requireOK(t, err)
	}
	read, err := x.Backend.ReadFixTaskFeedbackReports(x.Context, fix.ID)
	requireOK(t, err)
	if len(read.Reports) != 2 {
		t.Fatalf("read = %+v", read)
	}
	byID := map[string]store.FeedbackReport{}
	for _, report := range read.Reports {
		byID[report.ID] = report
	}
	got := byID[reply.ID]
	if got.EnvironmentID != "" || !got.IsReplyMessage() || got.MessageType != store.ReplyMessageProblem || got.Summary != "Hello" || got.Kind != store.FeedbackReportMessage {
		t.Fatalf("reply entry = %+v", got)
	}
	if byID[watcher.ID].IsReplyMessage() || byID[watcher.ID].Origin.Source != store.FeedbackSourceReport {
		t.Fatalf("watcher entry = %+v", byID[watcher.ID])
	}
	if !reflect.DeepEqual(read.EnvironmentNames, map[string]string{env.id: "Production"}) {
		t.Fatalf("environment names = %v", read.EnvironmentNames)
	}
	if links := read.Links[reply.ID]; len(links) != 1 || links[0].CrateID != f.crate.ID || read.Crates[f.crate.ID].Name != f.crate.Name {
		t.Fatalf("reply links = %+v crates %+v", links, read.Crates)
	}
}

func runReplyMessageFixCheckAndSignature(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	at := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	read := func() store.ActivityValidation {
		t.Helper()
		validation, err := x.Backend.ReadActivityValidation(x.Context, at)
		requireOK(t, err)
		return validation
	}
	before := read()
	reply := f.send("Hello", 0)
	afterWrite := read()
	if afterWrite.Signature == before.Signature {
		t.Fatal("a reply message left the activity signature unchanged")
	}
	if _, _, err := x.Backend.ReadFeedbackReport(x.Context, reply.ID); err != nil {
		t.Fatal(err)
	}
	if again := read(); again.Signature != afterWrite.Signature {
		t.Fatal("a read of a reply message changed the activity signature")
	}
	fix := mergedActTask(t, x, "")
	_, err := x.Backend.RecordFeedbackReportAct(actContext(x), store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: reply.ID, TaskID: fix.ID, At: feedbackTime(time.Minute)})
	requireOK(t, err)
	// No fix check is claimed for a reply message, whatever the merge.
	before = read()
	stored, claimed, err := x.Backend.ClaimFeedbackFixCheck(x.Context, store.FeedbackFixCheckClaim{ReportID: reply.ID, FixTaskID: fix.ID, MergeCommit: strings.Repeat("a", 40), Now: feedbackTime(time.Hour)})
	requireOK(t, err)
	if claimed || stored.FixCheckNextAttemptAt != nil {
		t.Fatalf("a fix check was claimed for a reply message: %+v", stored)
	}
	if after := read(); after.Signature != before.Signature {
		t.Fatal("a refused fix check claim changed the activity signature")
	}
	if store.FeedbackFixCheckDue(stored, strings.Repeat("a", 40), feedbackTime(time.Hour)) {
		t.Fatal("a reply message is due for a fix check")
	}
}

func runReplyMessageIsolation(t *testing.T, x Fixture) {
	f := newReplyFixture(t, x)
	foreign := foreignContext(t, x)
	if _, err := x.Backend.RecordReplyMessage(foreign, f.message("Hello", 0)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another workspace's link = %v, want ErrNotFound", err)
	}
	reply := f.send("Hello", 0)
	if _, err := x.Backend.GetFeedbackReport(foreign, reply.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("another workspace reads the reply message: %v", err)
	}
	page, err := x.Backend.ListFeedbackReports(foreign, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 10, NoEnvironment: store.FeedbackReportNoEnvironment(true)})
	requireOK(t, err)
	if page.Total != 0 {
		t.Fatalf("another workspace lists %d reply messages", page.Total)
	}
}
