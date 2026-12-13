package notifications

// Email copy, escaping, links, the subject line, and the task station
// (component-operator-notifications invariants 12 and 15;
// req-operator-notifications AC-2.1).

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	}
	for _, c := range cases {
		model := immediateView(c.event, c.workspace, c.publicURL)
		model.Belt = newBelt(c.event.Category, StationReview)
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
		{Category: CategoryFeedback, Label: "Feedback", Tone: toneFor(CategoryFeedback), Items: []digestItem{{Title: "New message", Summary: "A new message is in the Inbox.", URL: "https://c.example.test/w/ws/inbox?selected=rpt-1"}}}}}}}
	message, err := renderDigest(model)
	if err != nil {
		t.Fatalf("digest render failed")
	}
	want := "Your Conveyor digest has 3 items.\n\nWorkspace: <Team>\n\nApprovals\n- Task one: A plan waits for your approval.\n  https://c.example.test/w/ws/tasks/t1\n- Task two: The task is parked.\n\nFeedback\n- New message: A new message is in the Inbox.\n  https://c.example.test/w/ws/inbox?selected=rpt-1\n\nYou get this email because of your notification settings in Conveyor.\nTo change these emails, go to Settings:\nhttps://c.example.test/w/ws/settings\n"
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
		{"a feedback event has no title", Event{Category: CategoryFeedback, SubjectType: SubjectFeedbackReport, Title: "New feedback report", Summary: "A new feedback report is in the Inbox."},
			"FunnelFlux Pro", "A new feedback report is in the Inbox (FunnelFlux Pro)"},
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
		{ID: "e", WorkspaceID: "ws", Category: CategoryFeedback, SubjectType: SubjectFeedbackReport, SubjectID: "rpt-1", Title: "New message", Summary: "S", DeliverAfter: due},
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
		entry("e6", "ffp", CategoryFeedback, SubjectFeedbackReport, "rpt-1", "New feedback report", "A new feedback report is in the Inbox.", InboxPath("ffp", "", "rpt-1")),
		entry("e7", "ffp", CategoryCompletions, SubjectTask, "t3", "Create tags table", reasonSummary(ReasonMerged), TaskPath("ffp", "t3")),
		entry("e8", "ops", CategoryApprovals, SubjectTask, "t2", "Rotate the deploy key", reasonSummary("agent_question"), TaskPath("ops", "t2")),
	}
	digest, err := renderDigest(router.digestView(t.Context(), entries, nil, due))
	if err != nil {
		t.Fatalf("digest: render failed")
	}
	write("digest", digest)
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
