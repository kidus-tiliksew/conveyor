package httpapi

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// storeReplyMessage creates a reply link for the crate when it has none and
// stores one reply message through it, as the public message route will
// (component-feedback-reports invariant 35). No route stores one in this
// step, so the handler tests call the store.
func (h *reportRoutesHarness) storeReplyMessage(crate store.Crate, messageType, text string) (store.FeedbackReport, store.ReplyLink) {
	h.t.Helper()
	links := h.replyLinks()
	link, err := links.ActiveReplyLink(h.ctx, crate.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	if link == nil {
		issued, err := links.CreateReplyLink(h.userCtx, crate.ID)
		if err != nil {
			h.t.Fatal(err)
		}
		link = &issued.ReplyLink
	}
	h.advance(time.Second)
	report, err := h.st.RecordReplyMessage(h.ctx, store.ReplyMessage{LinkID: link.ID, Type: messageType, Text: text, ArrivedAt: h.clock()})
	if err != nil {
		h.t.Fatal(err)
	}
	return report, *link
}

// replyLinks answers the store's reply-link capability.
func (h *reportRoutesHarness) replyLinks() store.ReplyLinkStore {
	h.t.Helper()
	links, ok := h.st.(store.ReplyLinkStore)
	if !ok {
		h.t.Fatalf("store %T keeps no reply links", h.st)
	}
	return links
}

// recordAsks records the linking and fix check asks of the served reads.
func (h *reportRoutesHarness) recordAsks() func() []string {
	var mu sync.Mutex
	asked := []string{}
	h.server.feedbackLinkingAsked = func(_, reportID string) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, "link:"+reportID)
	}
	h.server.feedbackFixAsked = func(_, reportID string) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, "fix:"+reportID)
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Clone(asked)
		asked = asked[:0]
		return out
	}
}

// TestFeedbackReplyMessageServedShape proves the served reply message on
// every route that serves reports: a null environment, message_type, and
// reply with the link's ID, whether it is revoked, and the crate it belongs
// to; links_pending false; and no ask for linking or a fix check. A watcher's
// report, also one of kind message, keeps its environment and has neither
// message_type nor reply (component-feedback-reports v9 invariants 21, 35,
// 36, and 38; feature-production-feedback-people PE-3).
func TestFeedbackReplyMessageServedShape(t *testing.T) {
	h := newReportRoutesHarness(t)
	crate := h.crate("Spring")
	watcher := h.storeReport("note", func(entry *store.FeedbackReportEntry) { entry.Kind = store.FeedbackReportMessage })
	h.endLinking(watcher, nil, nil)
	reply, link := h.storeReplyMessage(crate, store.ReplyMessageRequest, "Please add <b>dark mode</b>\nthanks")
	asks := h.recordAsks()

	served := h.detail(reply.ID)
	if served["environment"] != nil || served["message_type"] != store.ReplyMessageRequest || served["links_pending"] != false ||
		served["in_inbox"] != true || served["in_inbox_reason"] != "new" || served["kind"] != store.FeedbackReportMessage || served["count"] != float64(1) ||
		served["summary"] != "Please add <b>dark mode</b>\nthanks" || served["key"] != reply.ID {
		t.Fatalf("served reply message = %v", served)
	}
	wantReply := map[string]any{"link_id": link.ID, "link_revoked": false, "crate": map[string]any{"id": crate.ID, "name": "Spring"}}
	if got, _ := json.Marshal(served["reply"]); string(got) != string(replyJSON(t, wantReply)) {
		t.Fatalf("reply = %s, want %s", got, replyJSON(t, wantReply))
	}
	links, _ := served["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["crate"].(map[string]any)["id"] != crate.ID || links[0].(map[string]any)["state"] != store.FeedbackReportLinkConfirmed {
		t.Fatalf("links = %v", served["links"])
	}
	if _, ok := served["fix_status"]; ok {
		t.Fatalf("a reply message with no fix task serves fix_status: %v", served["fix_status"])
	}
	fromWatcher := h.detail(watcher.ID)
	if environment, _ := fromWatcher["environment"].(map[string]any); environment == nil || environment["id"] != h.environment.ID {
		t.Fatalf("watcher environment = %v", fromWatcher["environment"])
	}
	for _, member := range []string{"message_type", "reply"} {
		if _, ok := fromWatcher[member]; ok {
			t.Fatalf("a watcher's report of kind message serves %s", member)
		}
	}
	// The list, the act answer, and the Inbox serve the same reply message.
	response := h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?no_environment=true", "")
	var listed []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || len(listed) != 1 || mustString(t, listed[0]) != mustString(t, served) {
		t.Fatalf("listed = %s err=%v", response.Body, err)
	}
	inbox := h.want(http.StatusOK, http.MethodGet, "/v1/next-actions?band=feedback", "")
	if !strings.Contains(inbox.Body.String(), `"reply":{"link_id":"`+link.ID+`"`) || !strings.Contains(inbox.Body.String(), `"environment":null`) {
		t.Fatalf("Inbox does not serve the reply message: %s", inbox.Body)
	}
	// The same message is no decision: the decisions band serves nothing here.
	if decisions := h.inbox("?band=decisions"); decisions.total != "0" || len(decisions.items) != 0 {
		t.Fatalf("decisions band total=%s items=%v, want none", decisions.total, decisions.items)
	}
	if got := asks(); len(got) != 0 {
		t.Fatalf("serving a reply message asked for %v", got)
	}
	// After a person removes its link to the crate and the crate's link is
	// replaced, reply still names the crate and states the revocation.
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActRemoveLink, ReportID: reply.ID, LinkID: store.FeedbackReportLinkID(reply.ID, 1)})
	if _, err := h.replyLinks().CreateReplyLink(h.userCtx, crate.ID); err != nil {
		t.Fatal(err)
	}
	after := h.detail(reply.ID)
	wantReply["link_revoked"] = true
	if got, _ := json.Marshal(after["reply"]); string(got) != string(replyJSON(t, wantReply)) || len(after["links"].([]any)) != 0 || after["in_inbox"] != false {
		t.Fatalf("after removal: reply=%s links=%v in_inbox=%v", got, after["links"], after["in_inbox"])
	}
}

// TestFeedbackReplyMessageFilters proves no_environment on the list route:
// true selects the reply messages, false the others, and true together with
// environment_id answers 400, as does a value other than true or false
// (component-feedback-reports invariant 21).
func TestFeedbackReplyMessageFilters(t *testing.T) {
	h := newReportRoutesHarness(t)
	crate := h.crate("Spring")
	watcher := h.storeReport("crash", nil)
	reply, _ := h.storeReplyMessage(crate, store.ReplyMessageProblem, "Broken")
	for _, c := range []struct {
		query string
		want  []string
	}{
		{"", []string{reply.ID, watcher.ID}},
		{"?no_environment=true", []string{reply.ID}},
		{"?no_environment=false", []string{watcher.ID}},
		{"?environment_id=" + h.environment.ID, []string{watcher.ID}},
		{"?environment_id=" + h.environment.ID + "&no_environment=false", []string{watcher.ID}},
		{"?crate_id=" + crate.ID + "&no_environment=true", []string{reply.ID}},
		{"?no_crate=true&no_environment=true", []string{}},
	} {
		if ids, total := h.list(c.query); !slices.Equal(ids, c.want) || total != itoa(len(c.want)) {
			t.Fatalf("list%s = %v total=%s, want %v", c.query, ids, total, c.want)
		}
	}
	for _, query := range []string{
		"?no_environment=true&environment_id=" + h.environment.ID,
		"?no_environment=yes",
		"?no_environment=",
		"?no_environment=true&no_environment=true",
	} {
		response := h.do(h.manager(), http.MethodGet, "/v1/feedback-reports"+query, "")
		requireJSONError(t, response, http.StatusBadRequest, "invalid_report_query")
		var body map[string]string
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body["field"] != "no_environment" {
			t.Fatalf("%s: body=%s", query, response.Body)
		}
	}
}

// TestFeedbackReplyMessageFixStatus proves the fix status of a reply
// message: the state no_environment, the real merge fact in fix_merged,
// pending false, and no other member, with no fix check asked for. A
// watcher's report keeps its states (component-feedback-reports invariant
// 37; req-production-feedback AC-8.5).
func TestFeedbackReplyMessageFixStatus(t *testing.T) {
	h := newReportRoutesHarness(t)
	crate := h.crate("Spring")
	unmergedReply, _ := h.storeReplyMessage(crate, store.ReplyMessageProblem, "First")
	mergedReply, _ := h.storeReplyMessage(crate, store.ReplyMessageProblem, "Second")
	watcher := h.storeReport("crash", nil)
	h.endLinking(watcher, nil, nil)
	open, merged := h.openTask(), h.mergedTask("")
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: unmergedReply.ID, TaskID: open.ID})
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: mergedReply.ID, TaskID: merged.ID})
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: watcher.ID, TaskID: merged.ID})
	asks := h.recordAsks()
	for _, c := range []struct {
		id   string
		want string
	}{
		{unmergedReply.ID, `{"fix_merged":false,"pending":false,"state":"no_environment"}`},
		{mergedReply.ID, `{"fix_merged":true,"pending":false,"state":"no_environment"}`},
	} {
		served := h.detail(c.id)
		if got := mustString(t, served["fix_status"]); got != c.want {
			t.Fatalf("fix_status of %s = %s, want %s", c.id, got, c.want)
		}
	}
	if state := h.detail(watcher.ID)["fix_status"].(map[string]any)["state"]; state == "no_environment" {
		t.Fatal("a watcher's report has the state no_environment")
	}
	for _, asked := range asks() {
		if asked == "fix:"+unmergedReply.ID || asked == "fix:"+mergedReply.ID {
			t.Fatalf("a reply message asked for a fix check: %s", asked)
		}
	}
}

// TestMCPFeedbackReportReplyMessages proves list_feedback_reports with
// no_environment, the served reply shape in its items, and the tool's
// ordinary validation error for no_environment true with environment_id,
// which reads nothing (component-feedback-reports invariants 21 and 24).
func TestMCPFeedbackReportReplyMessages(t *testing.T) {
	h := newReportRoutesHarness(t)
	crate := h.crate("Spring")
	watcher := h.storeReport("crash", nil)
	h.endLinking(watcher, nil, nil)
	reply, _ := h.storeReplyMessage(crate, store.ReplyMessageProblem, "Broken")
	args := map[string]any{"workspace_id": "alpha"}
	ids := func(page mcpReadPage) []string {
		out := []string{}
		for _, item := range page.Items {
			var report map[string]any
			if err := json.Unmarshal(item, &report); err != nil {
				t.Fatal(err)
			}
			out = append(out, report["id"].(string))
		}
		return out
	}
	if got := ids(readAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", true))); !slices.Equal(got, []string{reply.ID}) {
		t.Fatalf("no_environment true = %v", got)
	}
	if got := ids(readAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", false))); !slices.Equal(got, []string{watcher.ID}) {
		t.Fatalf("no_environment false = %v", got)
	}
	page := readAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", true))
	var item map[string]any
	if err := json.Unmarshal(page.Items[0], &item); err != nil || mustString(t, item) != mustString(t, h.detail(reply.ID)) {
		t.Fatalf("MCP item = %s", page.Items[0])
	}
	listed := 0
	h.server.feedbackReportsListed = func(store.FeedbackReportQuery, store.FeedbackReportPage) { listed++ }
	text := refusalAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", true, "environment_id", h.environment.ID))
	if !strings.Contains(text, "invalid no_environment") || listed != 0 {
		t.Fatalf("conflicting filters = %q, listed %d", text, listed)
	}
	refusalAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", "true"))
	if got := ids(readAs(t, h.handler, h.manager(), "list_feedback_reports", withArgs(args, "no_environment", false, "environment_id", h.environment.ID))); !slices.Equal(got, []string{watcher.ID}) {
		t.Fatalf("no_environment false with environment_id = %v", got)
	}
}

func replyJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func mustString(t *testing.T, value any) string {
	t.Helper()
	return string(replyJSON(t, value))
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}
