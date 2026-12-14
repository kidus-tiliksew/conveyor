package notifications

// Email copy, escaping, links, the subject line, and the task station
// (component-operator-notifications invariants 12 and 15;
// req-operator-notifications AC-2.1).

import (
	"context"
	"errors"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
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
	if want := "A plan waits for your approval: Fix <script>alert(1)</script> Bcc: x@example.test (Team & Co)"; message.Subject != want {
		t.Fatalf("subject = %q, want %q", message.Subject, want)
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
	report := testFeedbackEvent("ws", "rpt-1", true)
	if report.Category != CategoryFeedback || report.TargetPath != "/w/ws/inbox?selected=rpt-1" || report.ActorUserID != "" ||
		report.Key != "feedback_report:rpt-1" || report.SubjectType != SubjectFeedbackReport || report.SubjectID != "rpt-1" ||
		report.Title != "The export button does nothing." || report.Summary != "Problem from a reply link for crate Replies." {
		t.Errorf("report event is wrong: %+v", report)
	}
	fixed := fixedFeedbackEvent("ws", "rpt-1", false)
	if fixed.Key != report.Key || fixed.TargetPath != report.TargetPath || fixed.SubjectID != "rpt-1" || fixed.Category != CategoryFeedback ||
		fixed.Title != "New feedback report" || fixed.Summary != "A new feedback report is in the Inbox." || fixed.feedback != nil {
		t.Errorf("fixed report event is wrong: %+v", fixed)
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
	model := digestModel{Count: 1, SettingsURL: "https://c.example.test/w/ws/settings", Workspaces: []digestWorkspace{{ID: "ws", Name: "<Team>", Groups: []digestGroup{{Category: CategoryFeedback, Label: "Feedback", Items: []digestItem{{Title: "The export button does nothing.", Summary: "Problem from a reply link for crate Replies.", URL: "https://c.example.test/w/ws/inbox?selected=rpt-1"}}}}}}}
	message, err := renderDigest(model)
	if err != nil {
		t.Fatalf("render failed")
	}
	if !strings.Contains(message.Text, "\n- The export button does nothing.: Problem from a reply link for crate Replies.\n  https://c.example.test/w/ws/inbox?selected=rpt-1\n") {
		t.Fatalf("digest text does not hold the feedback row by its values")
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

// The plain-text parts render byte for byte what they rendered before the
// HTML redesign, at commit 0ed2948232f36b3c619111e709e7336101726150 (task
// body item 6). The inputs hold a long multi-line title and a long workspace
// name, which the subject cuts and the text part must not.
func TestPlainTextPartsMatchTheBaseline(t *testing.T) {
	long := strings.Repeat("Ünïcode title words ", 15) + "end"
	cases := []struct {
		label     string
		event     Event
		workspace string
		publicURL string
		want      string
	}{
		{"a task email with links", Event{WorkspaceID: "ws", Category: CategoryApprovals, SubjectType: SubjectTask, Title: "Fix <b>bold</b>\r\nsecond line " + long, Summary: "A plan waits for your approval.", TargetPath: TaskPath("ws", "t1")},
			strings.Repeat("Workspace ", 25), "https://conveyor.example.test/",
			"A plan waits for your approval.\n\nWorkspace: Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace Workspace\nItem: Fix <b>bold</b> second line Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode title words Ünïcode titl\n\nOpen it in Conveyor:\nhttps://conveyor.example.test/w/ws/tasks/t1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://conveyor.example.test/w/ws/settings\n"},
		{"a feedback email with no title and no links", Event{WorkspaceID: "ws", Category: CategoryFeedback, SubjectType: SubjectFeedbackReport, Summary: "A new feedback report is in the Inbox.", TargetPath: InboxPath("ws", "", "rpt-1")},
			"Team & Co", "",
			"A new feedback report is in the Inbox.\n\nWorkspace: Team & Co\nItem: Feedback\n\nYou get this email because of your notification settings in Conveyor.\n"},
		{"a feedback email for a report that cannot be read", fixedFeedbackEvent("ws", "rpt-1", true),
			"Team & Co", "https://conveyor.example.test",
			"A new message from a reply link is in the Inbox.\n\nWorkspace: Team & Co\nItem: New message\n\nOpen it in Conveyor:\nhttps://conveyor.example.test/w/ws/inbox?selected=rpt-1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://conveyor.example.test/w/ws/settings\n"},
		{"a feedback email for a watcher's report", testFeedbackEvent("ws", "rpt-1", false),
			"Team & Co", "https://conveyor.example.test",
			"A pre-stop hook failed on a pod of edge.\nAlert in Runtime production, service edge. Seen 2 times.\n\nWorkspace: Team & Co\n\nOpen it in Conveyor:\nhttps://conveyor.example.test/w/ws/inbox?selected=rpt-1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://conveyor.example.test/w/ws/settings\n"},
	}
	for _, c := range cases {
		model := immediateView(c.event, c.workspace, c.publicURL)
		if c.event.Category != CategoryFeedback {
			// A feedback email shows no station (invariant 15).
			model.Belt = newBelt(c.event.Category, StationReview)
		}
		message, err := renderImmediate(model)
		if err != nil {
			t.Fatalf("%s: render failed", c.label)
		}
		if message.Text != c.want {
			t.Errorf("%s: text part = %q, want the baseline %q", c.label, message.Text, c.want)
		}
	}
	model := digestModel{Count: 3, SettingsURL: "https://c.example.test/w/ws/settings", Workspaces: []digestWorkspace{{ID: "ws", Name: "<Team>", Groups: []digestGroup{
		{Category: CategoryApprovals, Label: "Approvals", Tone: toneFor(CategoryApprovals), Items: []digestItem{
			{Title: "Task one", Summary: "A plan waits for your approval.", URL: "https://c.example.test/w/ws/tasks/t1", Belt: newBelt(CategoryApprovals, StationPlan)},
			{Title: "Task two", Summary: "The task is parked."}}},
		{Category: CategoryFeedback, Label: "Feedback", Tone: toneFor(CategoryFeedback), Items: []digestItem{{Title: "A pre-stop hook failed on a pod of edge.", Summary: "Alert in Runtime production, service edge. Seen 2 times.", URL: "https://c.example.test/w/ws/inbox?selected=rpt-1"}}}}}}}
	message, err := renderDigest(model)
	if err != nil {
		t.Fatalf("digest render failed")
	}
	want := "Your Conveyor digest has 3 items.\n\nWorkspace: <Team>\n\nApprovals\n- Task one: A plan waits for your approval.\n  https://c.example.test/w/ws/tasks/t1\n- Task two: The task is parked.\n\nFeedback\n- A pre-stop hook failed on a pod of edge.: Alert in Runtime production, service edge. Seen 2 times.\n  https://c.example.test/w/ws/inbox?selected=rpt-1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://c.example.test/w/ws/settings\n"
	if message.Text != want {
		t.Errorf("digest text part = %q, want the baseline %q", message.Text, want)
	}
	if message.Subject != "Conveyor digest: 3 items" {
		t.Errorf("digest subject = %q, want the unchanged digest subject", message.Subject)
	}
}

// The Board column rule copies boardColumnFor (web/src/lib/activity.ts):
// one row per branch. latestReads is how many times the rule read the latest
// stage, so a row the task and next action settle reads nothing.
func TestBoardColumnTable(t *testing.T) {
	cases := []struct {
		label       string
		state       core.TaskState
		next        core.Stage
		kind        string
		latest      core.Stage
		want        BoardColumn
		latestReads int
	}{
		{"a merged task is in Completed", core.TaskMerged, core.StageReview, "merge_approval", core.StageReview, ColumnCompleted, 0},
		{"a closed task is in Completed", core.TaskClosed, core.StageSpec, "parked", core.StageSpec, ColumnCompleted, 0},
		{"merge_approval is in Merge", core.TaskAwaiting, core.StageSpec, "merge_approval", core.StageSpec, ColumnMerge, 0},
		{"merge_execution is in Merge", core.TaskApproved, "", "merge_execution", "", ColumnMerge, 0},
		{"check_hold is in Merge", core.TaskAwaiting, "", "check_hold", core.StageReview, ColumnMerge, 0},
		{"merge_conflict is in Merge", core.TaskRunning, core.StageImplement, "merge_conflict", "", ColumnMerge, 0},
		{"merging is in Merge", core.TaskApproved, "", "merging", "", ColumnMerge, 0},
		{"parked is in Triage", core.TaskParked, core.StageReview, "parked", core.StageReview, ColumnTriage, 0},
		{"dispatch_exhausted is in Triage", core.TaskRunning, core.StageImplement, "dispatch_exhausted", core.StageImplement, ColumnTriage, 0},
		{"a queued task reads its next stage first", core.TaskQueued, core.StageImplement, "queued", core.StageSpec, ColumnImplement, 0},
		{"a running task reads its next stage first", core.TaskRunning, core.StageVerify, "working", core.StageImplement, ColumnVerify, 0},
		{"a running task with no next stage reads its latest stage", core.TaskRunning, "", "working", core.StageReview, ColumnReview, 1},
		{"another state reads its latest stage first", core.TaskAwaiting, core.StageImplement, "plan_approval", core.StageSpec, ColumnPlan, 1},
		{"another state with no latest stage reads its next stage", core.TaskAwaiting, core.StageReview, "agent_question", "", ColumnReview, 1},
		{"spec is Plan", core.TaskAwaiting, "", "plan_approval", core.StageSpec, ColumnPlan, 1},
		{"implement is Implement", core.TaskQueued, core.StageImplement, "queued", "", ColumnImplement, 0},
		{"verify is Verify", core.TaskAwaiting, "", "verification_disposition", core.StageVerify, ColumnVerify, 1},
		{"review is Review", core.TaskRunning, core.StageReview, "working", "", ColumnReview, 0},
		{"merge is Merge", core.TaskApproved, core.StageMerge, "blocked", "", ColumnMerge, 1},
		{"a stage outside the five is Triage", core.TaskRunning, core.StageTriage, "working", "", ColumnTriage, 0},
		{"no stage at all is Triage", core.TaskAwaiting, "", "job_failure", "", ColumnTriage, 1},
	}
	for _, c := range cases {
		reads := 0
		got, err := boardColumn(c.state, c.next, c.kind, func() (core.Stage, error) { reads++; return c.latest, nil })
		if err != nil || got != c.want || reads != c.latestReads {
			t.Errorf("%s: column = %q after %d latest-stage reads, want %q after %d", c.label, got, reads, c.want, c.latestReads)
		}
	}
	if _, err := boardColumn(core.TaskAwaiting, "", "job_failure", func() (core.Stage, error) { return "", errors.New("marker read failed") }); err == nil {
		t.Errorf("a failed latest-stage read did not fail the column")
	}
	stations := []struct {
		column BoardColumn
		state  core.TaskState
		want   string
	}{
		{ColumnPlan, core.TaskAwaiting, StationPlan},
		{ColumnImplement, core.TaskRunning, StationImplement},
		{ColumnVerify, core.TaskRunning, StationVerify},
		{ColumnReview, core.TaskRunning, StationReview},
		{ColumnMerge, core.TaskAwaiting, StationMerge},
		{ColumnCompleted, core.TaskMerged, StationMerge},
		{ColumnCompleted, core.TaskClosed, ""},
		{ColumnTriage, core.TaskParked, ""},
	}
	for _, c := range stations {
		if got := stationFor(c.column, c.state); got != c.want {
			t.Errorf("station of %s for a %s task = %q, want %q", c.column, c.state, got, c.want)
		}
	}
}

// The subject line of an immediate email (task body item 5; invariant 12).
func TestImmediateSubjectTable(t *testing.T) {
	longTitle := strings.Repeat("Ünïcödé ", 40)
	longWorkspace := strings.Repeat("Wörkspace ", 10)
	cases := []struct {
		label     string
		event     Event
		workspace string
		want      string
	}{
		{"an ordinary task", Event{Category: CategoryApprovals, SubjectType: SubjectTask, Title: "Create SingleStore user_tags columnstore schema, migration, and billing tags store", Summary: "A plan waits for your approval."},
			"FunnelFlux Pro", "A plan waits for your approval: Create SingleStore user_tags columnstore schema, migration, and billing tags store (FunnelFlux Pro)"},
		{"a feedback report that cannot be read has no title part", Event{Category: CategoryFeedback, SubjectType: SubjectFeedbackReport, Title: "New feedback report", Summary: "A new feedback report is in the Inbox."},
			"FunnelFlux Pro", "A new feedback report is in the Inbox (FunnelFlux Pro)"},
		{"a reply message that cannot be read has no title part", fixedFeedbackEvent("ws", "rpt-1", true),
			"FunnelFlux Pro", "A new message from a reply link is in the Inbox (FunnelFlux Pro)"},
		{"an empty title is the category label", Event{Category: CategoryFailures, SubjectType: SubjectTask, Title: " \r\n ", Summary: "A job failed, and the task waits for you."},
			"Team", "A job failed, and the task waits for you: Failures (Team)"},
		{"a long title is cut with an ellipsis", Event{Category: CategoryCompletions, SubjectType: SubjectTask, Title: longTitle, Summary: "The task merged."},
			"Team", "The task merged: " + string([]rune(strings.TrimSpace(longTitle))[:200-len("The task merged")-len("Team")-5-1]) + "… (Team)"},
		{"a long workspace name is cut to 60 runes", Event{Category: CategoryProposals, SubjectType: SubjectDecision, Title: "Decision DEC-9", Summary: "A new decision waits for confirmation."},
			longWorkspace, "A new decision waits for confirmation: Decision DEC-9 (" + strings.TrimRight(string([]rune(longWorkspace)[:59]), " ") + "…)"},
		{"a title with a line break is one line", Event{Category: CategoryApprovals, SubjectType: SubjectTask, Title: "First line\r\nBcc: x@example.test third", Summary: "A plan waits for your approval."},
			"Team\nCo", "A plan waits for your approval: First line Bcc: x@example.test third (Team Co)"},
	}
	for _, c := range cases {
		got := immediateSubject(c.event, c.workspace)
		if got != c.want {
			t.Errorf("%s: subject = %q, want %q", c.label, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > maxTitleRunes {
			t.Errorf("%s: subject has %d runes, want at most %d", c.label, n, maxTitleRunes)
		}
		if strings.ContainsAny(got, "\r\n ") {
			t.Errorf("%s: subject holds a line break", c.label)
		}
		if summary := strings.TrimSuffix(c.event.Summary, "."); !strings.HasPrefix(got, summary+" (") && !strings.HasPrefix(got, summary+": ") {
			t.Errorf("%s: subject does not start with the whole summary", c.label)
		}
	}
	if got := immediateSubject(Event{Category: CategoryCompletions, SubjectType: SubjectTask, Title: longTitle, Summary: "The task merged."}, "Team"); utf8.RuneCountInString(got) != maxTitleRunes {
		t.Errorf("a cut subject has %d runes, want exactly %d", utf8.RuneCountInString(got), maxTitleRunes)
	}
	if got := immediateSubject(Event{Category: CategoryProposals, Title: "T", Summary: "S."}, longWorkspace); utf8.RuneCountInString(got[strings.LastIndex(got, "(")+1:len(got)-1]) != maxSubjectWorkspaceRunes {
		t.Errorf("a cut workspace name does not count its ellipsis toward the 60-rune bound")
	}
}

// currentLabel is the label cell of the station the crate sits at.
func currentLabel(category, station string) string {
	tone := toneFor(category)
	return `class="cv-tone-` + tone.Name + `" align="center" style="padding-top: 8px; font-family: -apple-system, 'Segoe UI', Helvetica, Arial, sans-serif; font-size: 11px; line-height: 16px; font-weight: 700; color: ` + string(tone.Text) + `;">` + station + `</td>`
}

// The belt marks the task's station, passes the stations before it, and
// shows the rest ahead. A Triage task and a proposal show no belt. A digest
// shows a small belt only on task rows (invariant 15).
func TestEmailStationRendering(t *testing.T) {
	columns := []struct {
		column  BoardColumn
		state   core.TaskState
		station string
	}{
		{ColumnPlan, core.TaskAwaiting, StationPlan},
		{ColumnImplement, core.TaskRunning, StationImplement},
		{ColumnVerify, core.TaskRunning, StationVerify},
		{ColumnReview, core.TaskRunning, StationReview},
		{ColumnMerge, core.TaskAwaiting, StationMerge},
	}
	for at, c := range columns {
		event := Event{WorkspaceID: "ws", Category: CategoryApprovals, SubjectType: SubjectTask, Title: "Task", Summary: "A plan waits for your approval."}
		model := immediateView(event, "Team", "https://c.example.test")
		model.Belt = newBelt(event.Category, stationFor(c.column, c.state))
		message, err := renderImmediate(model)
		if err != nil {
			t.Fatalf("%s: render failed", c.station)
		}
		if strings.Count(message.HTML, currentLabel(CategoryApprovals, c.station)) != 1 || strings.Count(message.HTML, "border: 2px solid #96590c") != 1 {
			t.Errorf("%s: the crate does not sit at its station once", c.station)
		}
		for i, name := range stationNames {
			passed := `class="cv-muted" align="center" style="padding-top: 8px; font-family: -apple-system, 'Segoe UI', Helvetica, Arial, sans-serif; font-size: 11px; line-height: 16px; font-weight: 500; color: #5e636e;">` + name + `</td>`
			ahead := `class="cv-ahead" align="center" style="padding-top: 8px; font-family: -apple-system, 'Segoe UI', Helvetica, Arial, sans-serif; font-size: 11px; line-height: 16px; font-weight: 500; color: #a3a7b1;">` + name + `</td>`
			if (i < at) != strings.Contains(message.HTML, passed) || (i > at) != strings.Contains(message.HTML, ahead) {
				t.Errorf("%s: station %s is not passed before the crate and ahead after it", c.station, name)
			}
		}
		if !strings.Contains(message.HTML, `border-radius: 7px 0 0 7px;`) || !strings.Contains(message.HTML, `border-radius: 0 7px 7px 0;`) || strings.Count(message.HTML, `class="cv-belt"`) != 5 {
			t.Errorf("%s: the belt does not have five segments with rounded ends", c.station)
		}
		if !strings.Contains(message.HTML, `>Approval</div>`) {
			t.Errorf("%s: the kicker is not the singular category name", c.station)
		}
	}
	triage := immediateView(Event{WorkspaceID: "ws", Category: CategoryFailures, SubjectType: SubjectTask, Title: "Parked", Summary: "The task is parked."}, "Team", "")
	triage.Belt = newBelt(CategoryFailures, stationFor(ColumnTriage, core.TaskParked))
	proposal := immediateView(Event{WorkspaceID: "ws", Category: CategoryProposals, SubjectType: SubjectDecision, Title: "Decision DEC-9", Summary: "A new decision waits for confirmation."}, "Team", "")
	for label, model := range map[string]immediateModel{"a Triage task": triage, "a proposal": proposal} {
		message, err := renderImmediate(model)
		if err != nil {
			t.Fatalf("%s: render failed", label)
		}
		if strings.Contains(message.HTML, `class="cv-belt"`) || !strings.Contains(message.HTML, `<div class="cv-rule" style="border-top: 1px solid #e8e9ed;`) {
			t.Errorf("%s: the email shows a belt, or no rule in its place", label)
		}
	}

	router := &Router{PublicURL: "https://c.example.test", Identities: newFakeStore(), Logf: func(string, ...any) {}}
	router.Tasks = func(_ context.Context, taskID string, _ time.Time) (TaskState, error) {
		switch taskID {
		case "review":
			return TaskState{State: core.TaskRunning, column: func(context.Context) (BoardColumn, error) { return ColumnReview, nil }}, nil
		case "parked":
			return TaskState{State: core.TaskParked, column: func(context.Context) (BoardColumn, error) { return ColumnTriage, nil }}, nil
		}
		return TaskState{}, store.ErrNotFound
	}
	due := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	entries := []store.NotificationDigestEntry{
		{ID: "a", WorkspaceID: "ws", Category: CategoryApprovals, SubjectType: SubjectTask, SubjectID: "review", Title: "At review", Summary: "S", DeliverAfter: due},
		{ID: "b", WorkspaceID: "ws", Category: CategoryFailures, SubjectType: SubjectTask, SubjectID: "parked", Title: "Parked", Summary: "S", DeliverAfter: due},
		{ID: "c", WorkspaceID: "ws", Category: CategoryFailures, SubjectType: SubjectTask, SubjectID: "gone", Title: "Gone", Summary: "S", DeliverAfter: due},
		{ID: "d", WorkspaceID: "ws", Category: CategoryProposals, SubjectType: SubjectDecision, SubjectID: "DEC-9", Title: "Decision DEC-9", Summary: "S", DeliverAfter: due},
		{ID: "e", WorkspaceID: "ws", Category: CategoryFeedback, SubjectType: SubjectFeedbackReport, SubjectID: "rpt-1", Title: "The export button does nothing.", Summary: "Problem from a reply link for crate Replies.", DeliverAfter: due},
	}
	view := router.digestView(t.Context(), entries, nil, due)
	var belts []string
	for _, group := range view.Workspaces[0].Groups {
		for _, item := range group.Items {
			if item.Belt != nil {
				belts = append(belts, item.Title+"@"+item.Belt.Current)
			}
		}
	}
	if len(belts) != 1 || belts[0] != "At review@Review" {
		t.Fatalf("digest belts = %q, want one on the task row at Review", belts)
	}
	message, err := renderDigest(view)
	if err != nil {
		t.Fatalf("digest render failed")
	}
	if strings.Count(message.HTML, "width: 18px; height: 8px;") != 1 || strings.Count(message.HTML, `class="cv-seg-ahead"`) != 1 || !strings.Contains(message.HTML, `font-weight: 700; color: #96590c;">Review</td>`) {
		t.Errorf("the digest does not render exactly one small belt at Review")
	}
}

// Every tone renders its closed colours in both emails, and hostile event,
// task, and workspace text stays escaped text: it reaches no style, class, or
// <style> value, and nothing renders ZgotmplZ (invariant 12).
func TestEmailTonesAndHostileText(t *testing.T) {
	hostile := `x" style="color:red" class="evil</style><style>body{background:url(https://evil.example.test/a.png)}</style>`
	for _, category := range Categories {
		tone := toneFor(category)
		event := Event{WorkspaceID: "ws", Category: category, SubjectType: SubjectTask, Title: hostile, Summary: "A plan waits for your approval.", TargetPath: TaskPath("ws", "t1")}
		model := immediateView(event, hostile, "https://c.example.test")
		model.Belt = newBelt(category, StationVerify)
		immediate, err := renderImmediate(model)
		if err != nil {
			t.Fatalf("%s: render failed", category)
		}
		view := digestModel{Count: 1, Workspaces: []digestWorkspace{{ID: "ws", Name: hostile, Groups: []digestGroup{{Category: category, Label: categoryLabel(category), Tone: tone, Items: []digestItem{
			{Title: hostile, Summary: hostile, URL: "https://c.example.test/w/ws/tasks/t1", Belt: newBelt(category, StationImplement)}}}}}}}
		digest, err := renderDigest(view)
		if err != nil {
			t.Fatalf("%s: digest render failed", category)
		}
		for label, html := range map[string]string{"immediate": immediate.HTML, "digest": digest.HTML} {
			if strings.Contains(html, "ZgotmplZ") {
				t.Errorf("%s %s: a value rendered as ZgotmplZ", category, label)
			}
			if strings.Contains(html, `style="color:red"`) || strings.Contains(html, "</style><style>") || strings.Count(html, "<style>") != 1 || strings.Contains(html, `class="evil`) {
				t.Errorf("%s %s: hostile text reached markup", category, label)
			}
			if !strings.Contains(html, `class="cv-tone-`+category+`"`) || !strings.Contains(html, "color: "+string(tone.Text)+";") || !strings.Contains(html, "background: "+string(tone.Fill)+";") || !strings.Contains(html, "solid "+string(tone.Edge)+";") {
				t.Errorf("%s %s: the tone class or colours are missing", category, label)
			}
			for _, remote := range []string{"<img", "<script", "<link", "@import", "src="} {
				if strings.Contains(html, remote) {
					t.Errorf("%s %s: the HTML loads a remote resource (%s)", category, label, remote)
				}
			}
		}
		if !strings.Contains(immediate.HTML, `<div style="display: none; max-height: 0; overflow: hidden; opacity: 0; color: transparent;">A plan waits for your approval. x&#34; style=`) {
			t.Errorf("%s: the hidden first line does not hold the summary and the title", category)
		}
	}
}

// previewDivOpen is the start tag of the hidden preview element, the first
// child of <body> in both HTML emails.
const previewDivOpen = `<div style="display: none; max-height: 0; overflow: hidden; opacity: 0; color: transparent;">`

// wantPreviewFiller is the filler after the preview text: 150 pairs of a
// zero-width non-joiner and a no-break space, 300 characters.
var wantPreviewFiller = strings.Repeat("\u200c\u00a0", 150)

// testTagPattern matches one tag of the fixed email templates. It is not an
// HTML parser and is fit only for these templates, whose attribute values
// hold no ">".
var testTagPattern = regexp.MustCompile(`<[^>]*>`)

// asciiLayout is the whitespace the templates put between tags.
const asciiLayout = " \t\r\n"

// emailBody returns the HTML between the end of the opening <body> tag and
// </body>.
func emailBody(page string) (string, bool) {
	start := strings.Index(page, "<body")
	if start < 0 {
		return "", false
	}
	open := strings.IndexByte(page[start:], '>')
	end := strings.Index(page, "</body>")
	if open < 0 || end < start+open+1 {
		return "", false
	}
	return page[start+open+1 : end], true
}

// bodyText is the text of an email body in document order: tags removed,
// then entities decoded once.
func bodyText(body string) string {
	return html.UnescapeString(testTagPattern.ReplaceAllString(body, ""))
}

// hiddenElement returns the decoded text of the hidden preview element when
// it is the first element of the body, after only layout whitespace.
func hiddenElement(page string) (string, bool) {
	body, ok := emailBody(page)
	if !ok {
		return "", false
	}
	body = strings.TrimLeft(body, asciiLayout)
	if !strings.HasPrefix(body, previewDivOpen) {
		return "", false
	}
	inner := body[len(previewDivOpen):]
	end := strings.Index(inner, "</div>")
	if end < 0 {
		return "", false
	}
	return html.UnescapeString(inner[:end]), true
}

// emailPreview returns the preview text of an HTML email without its filler,
// as the inbox preview reads it from the hidden element.
func emailPreview(page string) (string, bool) {
	text, ok := hiddenElement(page)
	if !ok || !strings.HasSuffix(text, wantPreviewFiller) {
		return "", false
	}
	return strings.TrimSuffix(text, wantPreviewFiller), true
}

// The digest's preview text: one sentence for each workspace in the email's
// order, a clean workspace name cut to maxSubjectWorkspaceRunes runes, the
// whole text cut to 200 runes, and the headline sentence for a model with no
// workspace (component-operator-notifications invariant 12;
// req-operator-notifications AC-2.2).
func TestDigestPreviewTable(t *testing.T) {
	group := func(category string, items int) digestGroup {
		return digestGroup{Category: category, Label: categoryLabel(category), Tone: toneFor(category), Items: make([]digestItem, items)}
	}
	workspace := func(name string, groups ...digestGroup) digestWorkspace {
		return digestWorkspace{ID: "ws-" + name, Name: name, Groups: groups}
	}
	name60 := strings.Repeat("x", 60)
	// Two 77-rune sentences, two joining spaces, and a third sentence of 44
	// runes make exactly 200 runes. One more rune in the third name passes 200.
	at200 := []digestWorkspace{workspace(name60, group(CategoryApprovals, 1)), workspace(strings.Repeat("y", 60), group(CategoryApprovals, 1)), workspace(strings.Repeat("z", 31), group(CategoryForum, 1))}
	over200 := []digestWorkspace{at200[0], at200[1], workspace(strings.Repeat("z", 32), group(CategoryForum, 1))}
	const hostile = `<b>Team</b> "Q" & 'Co'`
	cases := []struct {
		name  string
		model digestModel
		want  string
	}{
		{"one workspace with one group", digestModel{Count: 2, Workspaces: []digestWorkspace{workspace("FunnelFlux Pro", group(CategoryFeedback, 2))}}, "FunnelFlux Pro: 2 in Feedback."},
		{"one item in a group", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace("FunnelFlux Pro", group(CategoryApprovals, 1))}}, "FunnelFlux Pro: 1 in Approvals."},
		{"two workspaces with several groups", digestModel{Count: 4, Workspaces: []digestWorkspace{workspace("FunnelFlux Pro", group(CategoryApprovals, 1), group(CategoryFeedback, 2)), workspace("Conveyor", group(CategoryFailures, 1))}}, "FunnelFlux Pro: 1 in Approvals, 2 in Feedback. Conveyor: 1 in Failures."},
		{"a name with line breaks and runs of space", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(" Team\r\n\tOps  ", group(CategoryForum, 1))}}, "Team Ops: 1 in Forum."},
		{"a multibyte name of 60 runes", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(strings.Repeat("é", 60), group(CategoryForum, 1))}}, strings.Repeat("é", 60) + ": 1 in Forum."},
		{"a multibyte name of 61 runes", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(strings.Repeat("é", 61), group(CategoryForum, 1))}}, strings.Repeat("é", 59) + "…: 1 in Forum."},
		{"a name longer than the workspace bound", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(strings.Repeat("a", 70), group(CategoryCompletions, 1))}}, strings.Repeat("a", 59) + "…: 1 in Completions."},
		{"a cut name keeps its ellipsis after cleaning", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(strings.Repeat("a ", 40), group(CategoryCompletions, 1))}}, strings.TrimRight(strings.Repeat("a ", 30)[:59], " ") + "…: 1 in Completions."},
		{"a text of exactly 200 runes", digestModel{Count: 3, Workspaces: at200}, name60 + ": 1 in Approvals. " + strings.Repeat("y", 60) + ": 1 in Approvals. " + strings.Repeat("z", 31) + ": 1 in Forum."},
		{"a text that passes 200 runes", digestModel{Count: 3, Workspaces: over200}, name60 + ": 1 in Approvals. " + strings.Repeat("y", 60) + ": 1 in Approvals. " + strings.Repeat("z", 32) + ": 1 in Foru…"},
		{"a hostile workspace name", digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(hostile, group(CategoryApprovals, 1))}}, hostile + ": 1 in Approvals."},
		{"no workspace and one item", digestModel{Count: 1}, "Your Conveyor digest has 1 item."},
		{"no workspace and several items", digestModel{Count: 3}, "Your Conveyor digest has 3 items."},
		{"no workspace and no item", digestModel{Count: 0}, "Your Conveyor digest has 0 items."},
	}
	for _, c := range cases {
		got := digestPreview(c.model)
		if got != c.want {
			t.Errorf("%s: digestPreview = %q, want %q", c.name, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > maxPreviewRunes {
			t.Errorf("%s: the preview text has %d runes", c.name, n)
		}
		message, err := renderDigest(c.model)
		if err != nil {
			t.Fatalf("%s: render failed", c.name)
		}
		if preview, ok := emailPreview(message.HTML); !ok || preview != c.want {
			t.Errorf("%s: the rendered preview is %q (found %v), want %q", c.name, preview, ok, c.want)
		}
		if len(c.model.Workspaces) == 0 && !strings.Contains(message.HTML, ">"+c.want+"</h1>") {
			t.Errorf("%s: the preview text differs from the headline", c.name)
		}
	}
	if n := utf8.RuneCountInString(digestPreview(digestModel{Count: 3, Workspaces: at200})); n != maxPreviewRunes {
		t.Errorf("the text of exactly 200 runes has %d runes", n)
	}
	if got := digestPreview(digestModel{Count: 3, Workspaces: over200}); utf8.RuneCountInString(got) != maxPreviewRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("the cut text %q is not 200 runes ending in an ellipsis", got)
	}

	message, err := renderDigest(digestModel{Count: 1, Workspaces: []digestWorkspace{workspace(hostile, group(CategoryApprovals, 1))}})
	if err != nil {
		t.Fatalf("hostile: render failed")
	}
	if strings.Contains(message.HTML, "<b>") || strings.Contains(message.HTML, "</b>") {
		t.Errorf("the hostile workspace name reached the HTML as markup")
	}
	if !strings.Contains(message.HTML, previewDivOpen+`&lt;b&gt;Team&lt;/b&gt; &#34;Q&#34; &amp; &#39;Co&#39;: 1 in Approvals.`) {
		t.Errorf("the hidden element does not hold the escaped workspace name")
	}
}

// Both HTML emails open with the hidden preview element. Their body text in
// document order starts with the preview text and 300 filler characters,
// with only layout whitespace before the brand mark's "C"
// (component-operator-notifications invariant 12; req-operator-notifications
// AC-2.1, AC-2.2).
func TestHTMLEmailsStartWithPreviewText(t *testing.T) {
	event := Event{WorkspaceID: "ws", Category: CategoryApprovals, SubjectType: SubjectTask, Title: "Fix billing & tags", Summary: "A plan waits for your approval.", TargetPath: TaskPath("ws", "t1")}
	immediate, err := renderImmediate(immediateView(event, "FunnelFlux Pro", "https://c.example.test"))
	if err != nil {
		t.Fatalf("immediate: render failed")
	}
	feedback := digestGroup{Category: CategoryFeedback, Label: categoryLabel(CategoryFeedback), Tone: toneFor(CategoryFeedback), Items: []digestItem{{Title: "A pre-stop hook failed on a pod of auth-api.", Summary: "Alert in Runtime production, service auth-api. Seen 1 time."}, {Title: "A pre-stop hook failed on a pod of edge.", Summary: "Alert in Runtime production, service edge. Seen 2 times."}}}
	approvals := digestGroup{Category: CategoryApprovals, Label: categoryLabel(CategoryApprovals), Tone: toneFor(CategoryApprovals), Items: []digestItem{{Title: "Plan", Summary: "A plan waits for your approval."}}}
	failures := digestGroup{Category: CategoryFailures, Label: categoryLabel(CategoryFailures), Tone: toneFor(CategoryFailures), Items: []digestItem{{Title: "Stuck", Summary: "A task is parked."}}}
	digest, err := renderDigest(digestModel{Count: 4, Workspaces: []digestWorkspace{{ID: "ffp", Name: "FunnelFlux Pro", Groups: []digestGroup{approvals, feedback}}, {ID: "cv", Name: "Conveyor", Groups: []digestGroup{failures}}}})
	if err != nil {
		t.Fatalf("digest: render failed")
	}
	cases := []struct {
		name, html, preview string
	}{
		{"immediate", immediate.HTML, "A plan waits for your approval. Fix billing & tags"},
		{"digest", digest.HTML, "FunnelFlux Pro: 1 in Approvals, 2 in Feedback. Conveyor: 1 in Failures."},
	}
	for _, c := range cases {
		body, ok := emailBody(c.html)
		if !ok {
			t.Fatalf("%s: the HTML has no body", c.name)
		}
		if !strings.HasPrefix(strings.TrimLeft(body, asciiLayout), previewDivOpen) {
			t.Fatalf("%s: the first element of the body is not the hidden preview element", c.name)
		}
		if hidden, ok := hiddenElement(c.html); !ok || hidden != c.preview+wantPreviewFiller {
			t.Errorf("%s: the hidden element holds %q, want the preview text and the filler", c.name, hidden)
		}
		text := strings.TrimLeft(bodyText(body), asciiLayout)
		if !strings.HasPrefix(text, c.preview+wantPreviewFiller) {
			t.Fatalf("%s: the body text does not start with the preview text and the filler: %q", c.name, cutRunes(text, 120))
		}
		if n := utf8.RuneCountInString(wantPreviewFiller); n < 300 {
			t.Fatalf("the filler has %d characters", n)
		}
		rest := strings.TrimLeft(strings.TrimPrefix(text, c.preview+wantPreviewFiller), asciiLayout)
		if !strings.HasPrefix(rest, "C") || !strings.HasPrefix(strings.TrimLeft(rest[1:], asciiLayout), "Conveyor") {
			t.Errorf("%s: text other than layout whitespace comes between the filler and the brand mark: %q", c.name, cutRunes(rest, 40))
		}
	}
}

// TestWriteSampleEmails writes the sample emails of the task's visual check
// from the real templates when CONVEYOR_EMAIL_RENDER_DIR names a directory.
// It writes nothing otherwise.
func TestWriteSampleEmails(t *testing.T) {
	dir := os.Getenv("CONVEYOR_EMAIL_RENDER_DIR")
	if dir == "" {
		t.Skip("CONVEYOR_EMAIL_RENDER_DIR is not set")
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("CONVEYOR_EMAIL_RENDER_DIR is not a directory")
	}
	const publicURL = "https://conveyor.example.test"
	task := func(id string, state core.TaskState, next core.Stage, kind string, latest core.Stage) TaskState {
		return TaskState{Workspace: "ffp", Title: "Create SingleStore user_tags columnstore schema, migration, and billing tags store", State: state, Reason: kind,
			column: func(context.Context) (BoardColumn, error) {
				return boardColumn(state, next, kind, func() (core.Stage, error) { return latest, nil })
			}}
	}
	router := &Router{PublicURL: publicURL, Identities: newFakeStore(), Logf: func(string, ...any) {}}
	samples := []struct {
		name     string
		state    TaskState
		reason   string
		category string
	}{
		{"approval-at-plan", task("t1", core.TaskAwaiting, core.StageImplement, "plan_approval", core.StageSpec), "plan_approval", CategoryApprovals},
		{"failure-at-review", task("t2", core.TaskAwaiting, "", "job_failure", core.StageReview), "job_failure", CategoryFailures},
		{"completion-at-merge", task("t3", core.TaskMerged, "", "terminal", core.StageReview), ReasonMerged, CategoryCompletions},
		{"parked-task", task("t4", core.TaskParked, core.StageImplement, "parked", core.StageImplement), ReasonParked, CategoryFailures},
	}
	write := func(name string, message renderedEmail) {
		if err := os.WriteFile(filepath.Join(dir, name+".html"), []byte(message.HTML), 0o600); err != nil {
			t.Fatalf("write %s failed", name)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".txt"), []byte("Subject: "+message.Subject+"\n\n"+message.Text), 0o600); err != nil {
			t.Fatalf("write %s failed", name)
		}
		preview, ok := emailPreview(message.HTML)
		if !ok {
			t.Fatalf("%s: the HTML has no hidden preview element", name)
		}
		t.Logf("%s preview text: %s", name, preview)
	}
	for _, sample := range samples {
		event := router.taskEvent(sample.name, sample.state, sample.reason, sample.category, "event-1", "")
		model := immediateView(event, "FunnelFlux Pro", publicURL)
		model.Belt = router.eventBelt(t.Context(), event)
		message, err := renderImmediate(model)
		if err != nil {
			t.Fatalf("%s: render failed", sample.name)
		}
		write(sample.name, message)
	}
	proposal, _ := DecisionProposalEvent("ffp", core.Decision{ID: "DEC-162", Status: core.DecisionProposed}, "")
	message, err := renderImmediate(immediateView(proposal, "FunnelFlux Pro", publicURL))
	if err != nil {
		t.Fatalf("proposal: render failed")
	}
	write("proposal", message)

	router.Tasks = func(_ context.Context, taskID string, _ time.Time) (TaskState, error) {
		switch taskID {
		case "t1":
			return task("t1", core.TaskAwaiting, core.StageImplement, "plan_approval", core.StageSpec), nil
		case "t2":
			return task("t2", core.TaskAwaiting, "", "agent_question", core.StageImplement), nil
		case "t5":
			return task("t5", core.TaskAwaiting, "", "check_hold", core.StageReview), nil
		case "t4":
			return task("t4", core.TaskParked, core.StageImplement, "parked", core.StageImplement), nil
		case "t3":
			return task("t3", core.TaskMerged, "", "terminal", core.StageReview), nil
		}
		return TaskState{}, errors.New("task read failed")
	}
	due := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	entry := func(id, workspace, category, subjectType, subject, title, summary, path string) store.NotificationDigestEntry {
		return store.NotificationDigestEntry{ID: id, WorkspaceID: workspace, Category: category, SubjectType: subjectType, SubjectID: subject, Title: title, Summary: summary, TargetPath: path, DeliverAfter: due}
	}
	entries := []store.NotificationDigestEntry{
		entry("e1", "ffp", CategoryApprovals, SubjectTask, "t1", "Create SingleStore user_tags columnstore schema", reasonSummary("plan_approval"), TaskPath("ffp", "t1")),
		entry("e2", "ffp", CategoryFailures, SubjectTask, "t5", "Add billing export retries", reasonSummary("check_hold"), TaskPath("ffp", "t5")),
		entry("e3", "ffp", CategoryFailures, SubjectTask, "t4", "Move tag writes to the queue", reasonSummary(ReasonParked), TaskPath("ffp", "t4")),
		entry("e4", "ffp", CategoryFailures, SubjectTask, "t9", "A task whose read fails", reasonSummary("job_failure"), TaskPath("ffp", "t9")),
		entry("e5", "ffp", CategoryProposals, SubjectDecision, "DEC-162", "Decision DEC-162", "A new decision waits for confirmation.", InboxPath("ffp", "decisions", "decision:DEC-162")),
		entry("e6", "ffp", CategoryFeedback, SubjectFeedbackReport, "rpt-1", "A pre-stop hook failed on a pod of edge.", "Alert in Runtime production, service edge. Seen 2 times.", InboxPath("ffp", "", "rpt-1")),
		entry("e7", "ffp", CategoryCompletions, SubjectTask, "t3", "Create tags table", reasonSummary(ReasonMerged), TaskPath("ffp", "t3")),
		entry("e8", "ops", CategoryApprovals, SubjectTask, "t2", "Rotate the deploy key", reasonSummary("agent_question"), TaskPath("ops", "t2")),
	}
	digest, err := renderDigest(router.digestView(t.Context(), entries, nil, due))
	if err != nil {
		t.Fatalf("digest: render failed")
	}
	write("digest", digest)

	// The feedback samples of the visual check (task body item 8): the
	// immediate email and the digest for a watcher's report and for a reply
	// message, built from stored reports as the hooks and the flush build
	// them.
	details := store.FeedbackReportDetails{
		Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: "Runtime production"}},
		Replies:      map[string]store.FeedbackReportReply{"rl-1": {LinkID: "rl-1", CrateID: "cr-1", CrateName: "Checkout redesign"}},
	}
	watchers := []store.FeedbackReport{
		testWatcherReport("rpt-auth", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of auth-api.", "auth-api", 1),
		testWatcherReport("rpt-edge", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 2),
	}
	replies := []store.FeedbackReport{
		testReplyReport("rpt-reply-1", store.ReplyMessageProblem, "The export button on the billing page does nothing when I pick CSV."),
		testReplyReport("rpt-reply-2", store.ReplyMessageRequest, "Please add a way to filter invoices by customer tag."),
	}
	for name, report := range map[string]store.FeedbackReport{"feedback-watcher": watchers[1], "feedback-reply": replies[0]} {
		event, failed := FeedbackReportEvent("ffp", report, map[bool]string{false: "Runtime production", true: "Checkout redesign"}[report.IsReplyMessage()])
		if failed != "" {
			t.Fatalf("%s: the event fell back to the fixed copy", name)
		}
		message, err := renderImmediate(immediateView(event, "FunnelFlux Pro", publicURL))
		if err != nil {
			t.Fatalf("%s: render failed", name)
		}
		write(name, message)
	}
	for name, reports := range map[string][]store.FeedbackReport{"digest-feedback-watcher": watchers, "digest-feedback-reply": replies} {
		var rows []store.NotificationDigestEntry
		for i, report := range reports {
			row := feedbackRow(report, details)
			if row.Failed != "" {
				t.Fatalf("%s: a row fell back to the fixed copy", name)
			}
			rows = append(rows, entry("f"+itoa(i), "ffp", CategoryFeedback, SubjectFeedbackReport, report.ID, row.Title, row.Summary, InboxPath("ffp", "", report.ID)))
		}
		digest, err := renderDigest(router.digestView(t.Context(), rows, nil, due))
		if err != nil {
			t.Fatalf("%s: render failed", name)
		}
		write(name, digest)
	}
}

// TestForumEmailLabelsAndPath proves the Forum category's fixed copy, its
// dark-mode tone rule, and the escaped thread path (invariants 12 and 19).
func TestForumEmailLabelsAndPath(t *testing.T) {
	if kickerLabel(CategoryForum) != "Forum" || categoryLabel(CategoryForum) != "Forum" || toneFor(CategoryForum).Name != CategoryForum {
		t.Fatal("the Forum labels or tone differ")
	}
	message, err := renderImmediate(immediateView(Event{WorkspaceID: "ws", Category: CategoryForum, SubjectType: SubjectForumThread, Title: "T", Summary: "New reply from Ada.", TargetPath: ForumThreadPath("ws", "fth-1")}, "W", "https://c.example.test"))
	if err != nil {
		t.Fatal("render failed")
	}
	if !strings.Contains(message.HTML, ".cv-tone-forum { color: #6fd0c4 !important; }") {
		t.Fatal("the HTML part has no dark-mode rule for the Forum tone")
	}
	for _, c := range []struct{ workspace, thread, want string }{
		{"ws", "fth-1", "/w/ws/forum/fth-1"},
		{"w s", "a/b?c#d", "/w/w%20s/forum/a%2Fb%3Fc%23d"},
	} {
		if got := ForumThreadPath(c.workspace, c.thread); got != c.want {
			t.Errorf("ForumThreadPath(%q, %q) = %q, want %q", c.workspace, c.thread, got, c.want)
		}
	}
}

// TestFeedbackCopyTable proves the title and the line of a feedback email
// and digest row for each kind of report, the count words, the cuts, and
// each failure (component-operator-notifications v6 invariant 20).
func TestFeedbackCopyTable(t *testing.T) {
	long := func(word string, n int) string { return strings.Repeat(word, n) }
	watcher := func(kind, summary, service string, count int64) store.FeedbackReport {
		return testWatcherReport("rpt-1", kind, summary, service, count)
	}
	cases := []struct {
		label       string
		report      store.FeedbackReport
		name        string
		title, line string
		failed      string
	}{
		{"an alert with a service seen twice", watcher(store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 2), "Runtime production",
			"A pre-stop hook failed on a pod of edge.", "Alert in Runtime production, service edge. Seen 2 times.", ""},
		{"an error with no service seen once", watcher(store.FeedbackReportError, "Request failed", "", 1), "Runtime production",
			"Request failed", "Error in Runtime production. Seen 1 time.", ""},
		{"a watcher's message is no reply message", watcher(store.FeedbackReportMessage, "Disk at 91%", "db", 7), "Staging",
			"Disk at 91%", "Message in Staging, service db. Seen 7 times.", ""},
		{"a reply message of type problem", testReplyReport("rpt-1", store.ReplyMessageProblem, "The export button does nothing."), "Replies",
			"The export button does nothing.", "Problem from a reply link for crate Replies.", ""},
		{"a reply message of type request", testReplyReport("rpt-1", store.ReplyMessageRequest, "Please add a CSV export."), "Replies",
			"Please add a CSV export.", "Request from a reply link for crate Replies.", ""},
		{"text with markup and line breaks is one line", watcher(store.FeedbackReportError, "<b>Boom</b>\r\nat https://evil.example.test/x\tnext", "api\nweb", 3), "Prod\r\nEU",
			"<b>Boom</b> at https://evil.example.test/x next", "Error in Prod EU, service api web. Seen 3 times.", ""},
		{"a long summary is cut to the title bound", watcher(store.FeedbackReportError, long("ü", 300), "", 1), "Prod",
			long("ü", 199) + "…", "Error in Prod. Seen 1 time.", ""},
		{"long names share the line and the count stays", watcher(store.FeedbackReportAlert, "S", long("s", 700), 123456), long("é", 700),
			"S", "Alert in " + long("é", 280) + "…, service " + long("s", 279) + "…. Seen 123456 times.", ""},
		{"a short service leaves its space to the environment", watcher(store.FeedbackReportAlert, "S", "edge", 1), long("é", 700),
			"S", "Alert in " + long("é", 600-len("Alert in ")-len(", service edge")-len(". Seen 1 time.")-1) + "…, service edge. Seen 1 time.", ""},
		{"a short environment leaves its space to the service", watcher(store.FeedbackReportAlert, "S", long("s", 700), 1), "Prod",
			"S", "Alert in Prod, service " + long("s", 600-len("Alert in Prod, service ")-len(". Seen 1 time.")-1) + "…. Seen 1 time.", ""},
		{"a long environment with no service takes the line", watcher(store.FeedbackReportError, "S", "", 2), long("é", 700),
			"S", "Error in " + long("é", 600-len("Error in ")-len(". Seen 2 times.")-1) + "…. Seen 2 times.", ""},
		{"a long crate name is cut before the period", testReplyReport("rpt-1", store.ReplyMessageProblem, "S"), long("c", 700),
			"S", "Problem from a reply link for crate " + long("c", 600-len("Problem from a reply link for crate ")-2) + "….", ""},
		{"a blank summary cannot be named", watcher(store.FeedbackReportError, " \r\n ", "", 1), "Prod", "", "", "report"},
		{"an unknown kind cannot be named", watcher("warning", "S", "", 1), "Prod", "", "", "report"},
		{"a blank environment name", watcher(store.FeedbackReportError, "S", "", 1), " \t ", "", "", "environment_name"},
		{"a reply message of an unknown type", testReplyReport("rpt-1", "praise", "S"), "Replies", "", "", "report"},
		{"a blank crate name", testReplyReport("rpt-1", store.ReplyMessageRequest, "S"), "", "", "", "crate_name"},
	}
	for _, c := range cases {
		title, line, _, failed := feedbackCopy(c.report, c.name)
		if title != c.title || line != c.line || failed != c.failed {
			t.Errorf("%s: copy = %q / %q / %q, want %q / %q / %q", c.label, title, line, failed, c.title, c.line, c.failed)
		}
		if utf8.RuneCountInString(title) > maxTitleRunes || utf8.RuneCountInString(line) > maxSummaryRunes || !utf8.ValidString(title+line) {
			t.Errorf("%s: the copy is over its bound or not valid text", c.label)
		}
		event, eventFailed := FeedbackReportEvent("ws", c.report, c.name)
		wantTitle, wantSummary := c.title, c.line
		if c.failed != "" {
			wantTitle, wantSummary = fixedFeedbackCopy(c.report.IsReplyMessage())
		}
		if eventFailed != c.failed || event.Title != wantTitle || event.Summary != wantSummary || event.Key != "feedback_report:rpt-1" ||
			event.TargetPath != "/w/ws/inbox?selected=rpt-1" || (event.feedback == nil) != (c.failed != "") {
			t.Errorf("%s: event = %q / %q failed %q", c.label, event.Title, event.Summary, eventFailed)
		}
		row := feedbackRow(c.report, store.FeedbackReportDetails{
			Environments: map[string]store.FeedbackReportEnvironment{"env-1": {ID: "env-1", Name: c.name}},
			Replies:      map[string]store.FeedbackReportReply{"rl-1": {LinkID: "rl-1", CrateName: c.name}},
		})
		if row.Title != wantTitle || row.Summary != wantSummary || row.Failed != c.failed || row.EnvironmentID != c.report.EnvironmentID {
			t.Errorf("%s: digest row = %+v", c.label, row)
		}
	}
}

// TestFeedbackSubjectLineTable proves the subject line of an immediate
// feedback email: the kind, the environment's name, and the summary for a
// watcher's report, no text of the message for a reply message, and the
// bounds that keep the workspace part whole (invariant 20).
func TestFeedbackSubjectLineTable(t *testing.T) {
	event := func(report store.FeedbackReport, name string) Event {
		e, failed := FeedbackReportEvent("ws", report, name)
		if failed != "" {
			t.Fatalf("the event fell back to the fixed copy")
		}
		return e
	}
	longSummary := strings.Repeat("Ünïcödé summary ", 20)
	longEnvironment := strings.Repeat("Envïronment ", 30)
	longWorkspace := strings.Repeat("Wörkspace ", 10)
	cutWorkspace := strings.TrimRight(string([]rune(longWorkspace)[:59]), " ") + "…"
	budget := maxTitleRunes - len("New alert in ") - len(": ") - len(" (FunnelFlux Pro)")
	cases := []struct {
		label     string
		event     Event
		workspace string
		want      string
	}{
		{"an alert", event(testWatcherReport("rpt-1", store.FeedbackReportAlert, "A pre-stop hook failed on a pod of edge.", "edge", 2), "Runtime production"),
			"FunnelFlux Pro", "New alert in Runtime production: A pre-stop hook failed on a pod of edge. (FunnelFlux Pro)"},
		{"an error", event(testWatcherReport("rpt-1", store.FeedbackReportError, "Request failed", "", 1), "Prod"),
			"FunnelFlux Pro", "New error in Prod: Request failed (FunnelFlux Pro)"},
		{"a watcher's message", event(testWatcherReport("rpt-1", store.FeedbackReportMessage, "Disk at 91%", "", 1), "Prod"),
			"FunnelFlux Pro", "New message in Prod: Disk at 91% (FunnelFlux Pro)"},
		{"a reply message holds no text of the message", event(testReplyReport("rpt-1", store.ReplyMessageProblem, "My password is hunter2"), "Replies"),
			"FunnelFlux Pro", "New message from a reply link (FunnelFlux Pro)"},
		{"line breaks are one line", event(testWatcherReport("rpt-1", store.FeedbackReportError, "First\r\nBcc: x@example.test", "", 1), "Prod\nEU"),
			"Team\nCo", "New error in Prod EU: First Bcc: x@example.test (Team Co)"},
		{"both long: the environment gets half and the summary the rest", event(testWatcherReport("rpt-1", store.FeedbackReportAlert, longSummary, "", 1), longEnvironment),
			"FunnelFlux Pro", "New alert in " + cutRunes(strings.TrimSpace(longEnvironment), budget/2) + ": " + cutRunes(strings.TrimSpace(longSummary), budget-utf8.RuneCountInString(cutRunes(strings.TrimSpace(longEnvironment), budget/2))) + " (FunnelFlux Pro)"},
		{"a short summary leaves its space to the environment", event(testWatcherReport("rpt-1", store.FeedbackReportAlert, "Boom", "", 1), longEnvironment),
			"FunnelFlux Pro", "New alert in " + cutRunes(strings.TrimSpace(longEnvironment), budget-len("Boom")) + ": Boom (FunnelFlux Pro)"},
		{"a long workspace name keeps its part", event(testWatcherReport("rpt-1", store.FeedbackReportAlert, longSummary, "", 1), "Prod"),
			longWorkspace, "New alert in Prod: " + cutRunes(strings.TrimSpace(longSummary), maxTitleRunes-len("New alert in Prod: ")-len(" ()")-60) + " (" + cutWorkspace + ")"},
	}
	for _, c := range cases {
		got := immediateSubject(c.event, c.workspace)
		if got != c.want {
			t.Errorf("%s: subject = %q, want %q", c.label, got, c.want)
		}
		if n := utf8.RuneCountInString(got); n > maxTitleRunes {
			t.Errorf("%s: subject has %d runes", c.label, n)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Errorf("%s: subject holds a line break", c.label)
		}
	}
	if got := immediateSubject(cases[5].event, "FunnelFlux Pro"); utf8.RuneCountInString(got) != maxTitleRunes {
		t.Errorf("a subject with two long parts has %d runes, want exactly %d", utf8.RuneCountInString(got), maxTitleRunes)
	}
}

// TestFeedbackImmediateEmail renders a feedback email built from a report
// that was read: both parts show the title and then the line, the HTML part
// escapes report text and builds no link from it, the plain-text part prints
// it as one line, and the email shows no station (invariants 12, 15, and 20).
func TestFeedbackImmediateEmail(t *testing.T) {
	hostile := "<script>alert(1)</script> \"x\" & <a href=\"https://evil.example.test/x\">link</a>\r\nsecond line https://evil.example.test/y"
	e, failed := FeedbackReportEvent("ws", testWatcherReport("rpt-1", store.FeedbackReportError, hostile, "api", 4), "Prod <EU>")
	if failed != "" {
		t.Fatal("the event fell back to the fixed copy")
	}
	router := &Router{Logf: func(string, ...any) {}}
	model := immediateView(e, "Team", "https://c.example.test")
	model.Belt = router.eventBelt(t.Context(), e)
	message, err := renderImmediate(model)
	if err != nil || model.Belt != nil {
		t.Fatal("render failed or the email has a station")
	}
	title := "<script>alert(1)</script> \"x\" & <a href=\"https://evil.example.test/x\">link</a> second line https://evil.example.test/y"
	line := "Error in Prod <EU>, service api. Seen 4 times."
	if message.Subject != "New error in Prod <EU>: "+title+" (Team)" {
		t.Errorf("subject = %q", message.Subject)
	}
	wantText := title + "\n" + line + "\n\nWorkspace: Team\n\nOpen it in Conveyor:\nhttps://c.example.test/w/ws/inbox?selected=rpt-1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://c.example.test/w/ws/settings\n"
	if message.Text != wantText {
		t.Errorf("text part = %q, want %q", message.Text, wantText)
	}
	escTitle := "&lt;script&gt;alert(1)&lt;/script&gt; &#34;x&#34; &amp; &lt;a href=&#34;https://evil.example.test/x&#34;&gt;link&lt;/a&gt; second line https://evil.example.test/y"
	escLine := "Error in Prod &lt;EU&gt;, service api. Seen 4 times."
	for _, want := range []string{previewDivOpen + escTitle + " " + escLine + "‌", `color: #1d1f24;">` + escTitle + `</h1>`, `color: #33363d;">` + escLine + `</div>`} {
		if !strings.Contains(message.HTML, want) {
			t.Errorf("the HTML part lacks %q", want)
		}
	}
	if strings.Contains(message.HTML, "<script") || strings.Contains(message.HTML, `href="https://evil`) || strings.Count(message.HTML, `href="`) != 2 ||
		!strings.Contains(message.HTML, `href="https://c.example.test/w/ws/inbox?selected=rpt-1"`) || strings.Contains(message.HTML, "width: 18px; height: 8px;") {
		t.Errorf("the HTML part holds markup or a link from report text, or a station")
	}
	if strings.Index(message.HTML, escTitle+`</h1>`) > strings.Index(message.HTML, escLine+`</div>`) {
		t.Errorf("the HTML part does not show the title before the line")
	}
}

// TestDigestRowCellsByStation proves that a digest row with no station has
// one text cell across the whole row, and that a row with a station keeps
// its text cell and its 112 px station cell (task body item 5).
func TestDigestRowCellsByStation(t *testing.T) {
	stationRow := "<tr>\n<td class=\"cv-rule\" valign=\"top\" style=\"padding: 10px 0;\">\n<div style=\"font-size: 14px; line-height: 21px; font-weight: 500;\"><span class=\"cv-text\" style=\"color: #1d1f24;\">Task one</span></div>\n<div class=\"cv-muted\" style=\"font-size: 13px; line-height: 20px; color: #5e636e;\">A plan waits for your approval.</div>\n</td>\n<td class=\"cv-rule\" valign=\"top\" align=\"right\" width=\"112\" style=\"width: 112px; padding: 15px 0 10px 12px;\">"
	plainRow := "<tr>\n<td class=\"cv-rule\" valign=\"top\" colspan=\"2\" style=\"padding: 10px 0; border-top: 1px solid #e8e9ed;\">\n<div style=\"font-size: 14px; line-height: 21px; font-weight: 500;\"><span class=\"cv-text\" style=\"color: #1d1f24;\">A pre-stop hook failed on a pod of edge.</span></div>\n<div class=\"cv-muted\" style=\"font-size: 13px; line-height: 20px; color: #5e636e;\">Alert in Runtime production, service edge. Seen 2 times.</div>\n</td>\n</tr>"
	stationed := digestItem{Title: "Task one", Summary: "A plan waits for your approval.", Belt: newBelt(CategoryApprovals, StationPlan)}
	plain := digestItem{Title: "A pre-stop hook failed on a pod of edge.", Summary: "Alert in Runtime production, service edge. Seen 2 times."}
	cases := []struct {
		label              string
		items              []digestItem
		colspans, stations int
	}{
		{"a station row then a row with no station", []digestItem{stationed, plain}, 1, 1},
		{"rows with no station only", []digestItem{plain, plain}, 2, 0},
		{"station rows only", []digestItem{stationed, stationed}, 0, 2},
	}
	for _, c := range cases {
		model := digestModel{Count: len(c.items), Workspaces: []digestWorkspace{{ID: "ws", Name: "Team", Groups: []digestGroup{{Category: CategoryApprovals, Label: "Approvals", Tone: toneFor(CategoryApprovals), Items: c.items}}}}}
		message, err := renderDigest(model)
		if err != nil {
			t.Fatalf("%s: render failed", c.label)
		}
		if got := strings.Count(message.HTML, `colspan="2"`); got != c.colspans {
			t.Errorf("%s: %d full-width cells, want %d", c.label, got, c.colspans)
		}
		if got := strings.Count(message.HTML, `width="112"`); got != c.stations {
			t.Errorf("%s: %d station cells, want %d", c.label, got, c.stations)
		}
		if c.colspans > 0 && c.stations > 0 && (!strings.Contains(message.HTML, stationRow) || !strings.Contains(message.HTML, plainRow)) {
			t.Errorf("%s: a row's cells are not as expected", c.label)
		}
	}
}
