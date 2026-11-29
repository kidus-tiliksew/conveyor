package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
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

	// A task a report links to, and a task with no report, get neither key.
	for _, other := range []core.Task{cause, plain} {
		fields := contract(other, claim(other))
		for _, key := range []string{"fix_reports", "fix_reports_truncated"} {
			if raw, found := fields[key]; found {
				t.Fatalf("order of %s carries %s=%s", other.ID, key, raw)
			}
		}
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
