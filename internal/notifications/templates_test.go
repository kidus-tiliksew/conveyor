package notifications

// Email copy, escaping, and links (component-operator-notifications
// invariant 12; req-operator-notifications AC-2.1).

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestImmediateEmailEscapesAndLinks(t *testing.T) {
	event := Event{WorkspaceID: "ws", Key: "k", Category: CategoryApprovals, Title: "Fix <script>alert(1)</script>\r\nBcc: x@example.test",
		Summary: "A plan waits for your approval.", TargetPath: TaskPath("ws", "t1")}
	message, err := renderImmediate(immediateView(event, "Team & Co", "https://conveyor.example.test"))
	if err != nil {
		t.Fatalf("render failed")
	}
	if strings.ContainsAny(message.Subject, "\r\n") {
		t.Fatalf("the subject holds a line break")
	}
	if strings.Contains(message.HTML, "<script>") || !strings.Contains(message.HTML, "&lt;script&gt;") || !strings.Contains(message.HTML, "Team &amp; Co") {
		t.Fatalf("the HTML part does not escape values")
	}
	for _, part := range []string{message.Text, message.HTML} {
		if !strings.Contains(part, "https://conveyor.example.test/w/ws/tasks/t1") || !strings.Contains(part, "https://conveyor.example.test/w/ws/settings") {
			t.Fatalf("a part lacks the subject link or the Settings link")
		}
	}
	if strings.Count(message.Text, "\n") < 4 || strings.Contains(message.Text, "\r") {
		t.Fatalf("the text part is not plain lines")
	}
}

func TestEmailsOmitLinksWithoutPublicURL(t *testing.T) {
	for i, publicURL := range []string{"", "  ", "ftp://conveyor.example.test", "not a url", "https://", "https://conveyor.example.test/#section", "https://conveyor.example.test/?a=b", "https://conveyor.example.test/?", "https://conveyor.example.test/#", "https://user:pass@conveyor.example.test"} {
		message, err := renderImmediate(immediateView(Event{WorkspaceID: "ws", Category: CategoryFailures, Title: "T", Summary: "S", TargetPath: TaskPath("ws", "t1")}, "ws", publicURL))
		if err != nil {
			t.Fatalf("render failed")
		}
		if strings.Contains(message.Text, "/w/ws") || strings.Contains(message.HTML, "href") {
			t.Errorf("public URL case %d: the email carries a link", i)
		}
	}
}

func TestLinkRefusesUntrustedPaths(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/w/ws/tasks/t1", "https://c.example.test/base/w/ws/tasks/t1"},
		{"//evil.example.test/x", ""},
		{"w/ws", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := link("https://c.example.test/base/", c.path); got != c.want {
			t.Errorf("link(%q) = %q, want %q", c.path, got, c.want)
		}
	}
	if got := TaskPath("a b", "t/1"); got != "/w/a%20b/tasks/t%2F1" {
		t.Errorf("TaskPath does not escape its segments: %q", got)
	}
	if got := InboxPath("ws", "decisions", "requirement:req-1:2"); got != "/w/ws/inbox?band=decisions&selected=requirement%3Areq-1%3A2" {
		t.Errorf("InboxPath = %q", got)
	}
	if got := MonitorPath("ws"); got != "/w/ws/monitor" {
		t.Errorf("MonitorPath = %q", got)
	}
}

func TestEventBuildersTable(t *testing.T) {
	requirement, ok := RequirementProposalEvent("ws", "Title", core.RequirementVersion{RequirementID: "req-1", Version: 3}, "usr_a")
	if !ok || requirement.Key != "requirement:req-1:v3" || requirement.SubjectID != "req-1@v3" || requirement.ActorUserID != "usr_a" || requirement.Category != CategoryProposals {
		t.Errorf("requirement proposal event is wrong")
	}
	if _, ok := RequirementProposalEvent("ws", "Title", core.RequirementVersion{RequirementID: "req-1", Version: 3, Confirmed: true}, ""); ok {
		t.Errorf("a confirmed requirement version notified")
	}
	design, ok := SystemDesignProposalEvent("ws", "", core.SystemDesignVersion{DocumentID: "component-x", Version: 2}, "")
	if !ok || design.Key != "system_design:component-x:v2" || design.Title != "component-x" {
		t.Errorf("design proposal event is wrong")
	}
	if _, ok := SystemDesignProposalEvent("ws", "", core.SystemDesignVersion{DocumentID: "component-x", Version: 2, Confirmed: true}, ""); ok {
		t.Errorf("a confirmed design version notified")
	}
	if _, ok := RequirementProposalEvent("ws", "Title", core.RequirementVersion{RequirementID: "req-1", Version: 3, Deduplicated: true}, ""); ok {
		t.Errorf("a deduplicated requirement version notified")
	}
	if _, ok := SystemDesignProposalEvent("ws", "", core.SystemDesignVersion{DocumentID: "component-x", Version: 2, Deduplicated: true}, ""); ok {
		t.Errorf("a deduplicated design version notified")
	}
	if _, ok := DecisionProposalEvent("ws", core.Decision{ID: "DEC-1", Status: core.DecisionConfirmed}, ""); ok {
		t.Errorf("a confirmed decision notified")
	}
	drift := DriftEvent("ws", "drift-1", "conveyor")
	if drift.TargetPath != "/w/ws/monitor" || drift.Key != "drift:drift-1" || drift.Category != CategoryProposals {
		t.Errorf("drift event is wrong")
	}
	report := FeedbackReportEvent("ws", "rpt-1", true)
	if report.Category != CategoryFeedback || report.TargetPath != "/w/ws/inbox?selected=rpt-1" || report.ActorUserID != "" {
		t.Errorf("report event is wrong")
	}
	for _, key := range []string{requirement.Key, design.Key, drift.Key, report.Key} {
		if len(occurrenceKey("ws", key)) > 512 {
			t.Errorf("an occurrence key is over the stored bound")
		}
	}
	long := occurrenceKey("ws", strings.Repeat("x", 600))
	if len(long) > 512 || long != occurrenceKey("ws", strings.Repeat("x", 600)) {
		t.Errorf("a long occurrence key is not bounded and stable")
	}
}

func TestDigestEmailCopy(t *testing.T) {
	model := digestModel{Count: 1, SettingsURL: "https://c.example.test/w/ws/settings", Workspaces: []digestWorkspace{{ID: "ws", Name: "<Team>", Groups: []digestGroup{{Category: CategoryFeedback, Label: "Feedback", Items: []digestItem{{Title: "New message", Summary: "A new message is in the Inbox.", URL: "https://c.example.test/w/ws/inbox?selected=rpt-1"}}}}}}}
	message, err := renderDigest(model)
	if err != nil {
		t.Fatalf("render failed")
	}
	if message.Subject != "Conveyor digest: 1 item" || !strings.Contains(message.Text, "has 1 item.") {
		t.Fatalf("digest copy does not count one item")
	}
	if strings.Contains(message.HTML, "<Team>") || !strings.Contains(message.HTML, "&lt;Team&gt;") {
		t.Fatalf("digest HTML does not escape the workspace name")
	}
	if !strings.Contains(message.Text, "Feedback") || !strings.Contains(message.HTML, "selected=rpt-1") {
		t.Fatalf("digest lacks its group or its link")
	}
}

func TestCleanLineTable(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{" a\r\nb\tc ", "a b c"},
		{"a\x00b", "a b"},
		{strings.Repeat("é", 250), strings.Repeat("é", 200)},
	}
	for _, c := range cases {
		if got := cleanLine(c.in, maxTitleRunes); got != c.want {
			t.Errorf("cleanLine(%q) = %q", c.in, got)
		}
	}
}
