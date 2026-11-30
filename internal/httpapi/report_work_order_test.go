package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/reports"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// TestMCPFeedbackReportFixTaskWorkOrder: get_work_order delivers
// fix_reports and fix_reports_truncated for an order of a report's fix task,
// with the report's fields and the fixed status, and delivers neither key
// for the order of a task that a report only links to or of a task with no
// report. The tool's description names both fields
// (component-feedback-reports invariant 34; component-mcp-protocol;
// req-production-feedback AC-10.5).
func TestMCPFeedbackReportFixTaskWorkOrder(t *testing.T) {
	h := newReportRoutesHarness(t)
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	h.server.WorkOrders = &workorder.Service{Store: h.st, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return &config.Config{Workspace: "alpha"}, nil }}
	fix, plain := h.openTask(), h.openTask()
	cause := h.mergedTask("")
	report := h.storeReport("fix-crash", func(entry *store.FeedbackReportEntry) { entry.Service = "api" })
	h.endLinking(report, []store.FeedbackReportLinkCandidate{{TaskID: cause.ID, Evidence: []store.FeedbackReportEvidence{
		{Kind: store.FeedbackEvidenceLine, File: "cmd/main.go", Line: 3, Commit: strings.Repeat("e", 40)}}}}, nil)
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})

	claim := func(task core.Task) string {
		t.Helper()
		id := task.ID + "-implement-1"
		if err := h.st.CreateJob(h.ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
		if _, err := storetest.For(h.st).ClaimWorkOrder(h.ctx, id, core.WorkOrderClaim{SessionID: "session-" + task.ID, ClientToken: "token", Lease: time.Minute}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	contract := func(task core.Task, order string) map[string]json.RawMessage {
		t.Helper()
		text := mcpToolText(t, h.handler, h.manager(), "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": order, "session_id": "session-" + task.ID})
		return decodeFields(t, []byte(text))
	}

	fields := contract(fix, claim(fix))
	if string(fields["fix_reports_truncated"]) != "false" {
		t.Fatalf("fix_reports_truncated=%s, want false", fields["fix_reports_truncated"])
	}
	var entries []struct {
		ID          string  `json:"id"`
		Kind        string  `json:"kind"`
		Summary     string  `json:"summary"`
		Environment string  `json:"environment"`
		Service     *string `json:"service"`
		Count       int64   `json:"count"`
		State       string  `json:"state"`
		Links       []struct {
			State string `json:"state"`
			Task  *struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"task"`
			Evidence []map[string]any `json:"evidence"`
		} `json:"links"`
		LinksTruncated bool `json:"links_truncated"`
		FixStatus      struct {
			State     string `json:"state"`
			FixMerged *bool  `json:"fix_merged"`
		} `json:"fix_status"`
	}
	if err := json.Unmarshal(fields["fix_reports"], &entries); err != nil {
		t.Fatalf("fix_reports=%s err=%v", fields["fix_reports"], err)
	}
	if len(entries) != 1 {
		t.Fatalf("fix_reports=%s, want one entry", fields["fix_reports"])
	}
	entry := entries[0]
	if entry.ID != report.ID || entry.Kind != store.FeedbackReportError || entry.Summary != report.Summary || entry.Environment != "Production" ||
		entry.Service == nil || *entry.Service != "api" || entry.Count != 1 || entry.State != store.FeedbackReportOpen || entry.LinksTruncated {
		t.Fatalf("entry=%+v", entry)
	}
	if len(entry.Links) != 1 || entry.Links[0].Task == nil || entry.Links[0].Task.ID != cause.ID || entry.Links[0].State != store.FeedbackReportLinkPossible || len(entry.Links[0].Evidence) != 1 {
		t.Fatalf("links=%+v", entry.Links)
	}
	if entry.FixStatus.State != "not_live_yet" || entry.FixStatus.FixMerged == nil || *entry.FixStatus.FixMerged {
		t.Fatalf("fix_status=%+v", entry.FixStatus)
	}
	if strings.Contains(string(fields["task"]), report.Summary) || strings.Contains(string(fields["lineage_context"]), report.Summary) {
		t.Fatal("the task row or the lineage context carries the report")
	}

	// A reply message's entry has a null environment, its message_type, the
	// source reply_link, and fix_status no_environment with fix_merged false
	// (component-feedback-reports invariant 34; feature-production-feedback-people
	// PE-3).
	replyFix := h.openTask()
	reply, _ := h.storeReplyMessage(h.crate("Replies"), store.ReplyMessageProblem, "Export \"fails\"\n<now>")
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: reply.ID, TaskID: replyFix.ID})
	replyFields := contract(replyFix, claim(replyFix))
	var replyEntries []map[string]json.RawMessage
	if err := json.Unmarshal(replyFields["fix_reports"], &replyEntries); err != nil || len(replyEntries) != 1 {
		t.Fatalf("reply fix_reports=%s err=%v", replyFields["fix_reports"], err)
	}
	for member, want := range map[string]string{
		"id": `"` + reply.ID + `"`, "source": `"reply_link"`, "environment": "null", "message_type": `"problem"`, "kind": `"message"`,
		"fix_status": `{"state":"no_environment","fix_merged":false}`, "summary": string(replyJSON(t, reply.Summary)), "service": "null",
	} {
		if got := string(replyEntries[0][member]); got != want {
			t.Fatalf("reply entry %s=%s, want %s", member, got, want)
		}
	}

	// A task a report links to, and a task with no report, get neither key.
	for _, other := range []core.Task{cause, plain} {
		fields := contract(other, claim(other))
		for _, key := range []string{"fix_reports", "fix_reports_truncated"} {
			if raw, found := fields[key]; found {
				t.Fatalf("order of %s carries %s=%s", other.ID, key, raw)
			}
		}
	}

	// A fix task whose reports fill the byte bound: the field the tool
	// returns, decoded and encoded alone, is at most 8,192 bytes, and the
	// next report by ID fits in neither form.
	full := h.openTask()
	fullReports := storeBoundFillingReports(h, full)
	fields = contract(full, claim(full))
	var served []reports.FixReportEntry
	if err := json.Unmarshal(fields["fix_reports"], &served); err != nil {
		t.Fatalf("fix_reports=%.300s err=%v", fields["fix_reports"], err)
	}
	alone, err := json.Marshal(served)
	if err != nil {
		t.Fatal(err)
	}
	if len(served) == 0 || len(served) >= len(fullReports) || len(alone) > reports.MaxFixReportsBytes {
		t.Fatalf("%d entries of %d reports in %d bytes, want some entries within %d bytes", len(served), len(fullReports), len(alone), reports.MaxFixReportsBytes)
	}
	if string(fields["fix_reports_truncated"]) != "true" {
		t.Fatalf("fix_reports_truncated=%s, want true", fields["fix_reports_truncated"])
	}
	for i, entry := range served {
		if entry.ID != fullReports[i].ID || len(entry.Links) != 0 || !entry.LinksTruncated || entry.Source != reports.FixReportSourceWatcher {
			t.Fatalf("entry %d = %s with %d links, links truncated %t, source %q; want %s without links", i, entry.ID, len(entry.Links), entry.LinksTruncated, entry.Source, fullReports[i].ID)
		}
	}
	// The next candidate without its links is the last entry with the next
	// report's ID and summary. It does not fit, so with its links it does
	// not fit either.
	next := served[len(served)-1]
	next.ID, next.Summary = fullReports[len(served)].ID, fullReports[len(served)].Summary
	if size := reports.FixReportsBytes(append(slices.Clone(served), next)); size <= reports.MaxFixReportsBytes {
		t.Fatalf("the next report fits without links in %d bytes, so the fixture does not fill the bound", size)
	}

	description := ""
	for _, tool := range mcpTools() {
		if tool["name"] == "get_work_order" {
			description = fmt.Sprint(tool["description"])
		}
	}
	for _, want := range []string{"fix_reports", "fix_reports_truncated", "untrusted background"} {
		if !strings.Contains(description, want) {
			t.Fatalf("get_work_order description lacks %q: %s", want, description)
		}
	}
}

// storeBoundFillingReports stores reports.MaxFixReports reports with
// summaries of reports.MaxFixReportSummary characters, each linked to the
// same reports.MaxFixReportLinks merged tasks with
// reports.MaxFixReportEvidence pieces of evidence per link, records fix as
// their fix task, and returns them in ID order.
func storeBoundFillingReports(h *reportRoutesHarness, fix core.Task) []store.FeedbackReport {
	h.t.Helper()
	causes := make([]core.Task, reports.MaxFixReportLinks)
	for i := range causes {
		causes[i] = h.mergedTask("")
	}
	evidence := make([]store.FeedbackReportEvidence, reports.MaxFixReportEvidence)
	for i := range evidence {
		evidence[i] = store.FeedbackReportEvidence{Kind: store.FeedbackEvidenceLine, File: fmt.Sprintf("cmd/bound%d.go", i), Line: i + 1, Commit: strings.Repeat("f", 40)}
	}
	candidates := make([]store.FeedbackReportLinkCandidate, len(causes))
	for i, cause := range causes {
		candidates[i] = store.FeedbackReportLinkCandidate{TaskID: cause.ID, Evidence: evidence}
	}
	stored := make([]store.FeedbackReport, reports.MaxFixReports)
	for i := range stored {
		head := []rune(fmt.Sprintf("Bound report %03d ", i))
		pad := []rune(strings.Repeat("Größe überschritten ", reports.MaxFixReportSummary))
		summary := string(append(head, pad[:reports.MaxFixReportSummary-len(head)]...))
		stored[i] = h.storeReport(fmt.Sprintf("bound-%03d", i), func(entry *store.FeedbackReportEntry) { entry.Summary = summary })
		if got := utf8.RuneCountInString(stored[i].Summary); got != reports.MaxFixReportSummary {
			h.t.Fatalf("report %s stores a summary of %d characters", stored[i].ID, got)
		}
		h.endLinking(stored[i], candidates, nil)
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: stored[i].ID, TaskID: fix.ID})
	}
	slices.SortFunc(stored, func(a, b store.FeedbackReport) int { return strings.Compare(a.ID, b.ID) })
	return stored
}
