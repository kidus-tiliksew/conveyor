package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// Progress report counts, closing reports, and report pages
// (component-web-task-surfaces invariants 74 and 75; req-operator-next-action
// AC-7.8).

func progressReportEvent(taskID string, id int64, minute int, orderID, message string) core.Event {
	payload, _ := json.Marshal(map[string]any{"work_order_id": orderID, "message": message})
	return ledgerEvent(taskID, id, time.Duration(minute)*time.Minute, progressReportedEventKind, string(payload))
}

func workOrderStateEvent(taskID string, id int64, minute int, kind, orderID string, state core.WorkOrderState) core.Event {
	payload, _ := json.Marshal(map[string]any{"id": orderID, "task_id": taskID, "state": state})
	return ledgerEvent(taskID, id, time.Duration(minute)*time.Minute, kind, string(payload))
}

func TestTaskProgressReportsSummaryFold(t *testing.T) {
	const task = "fold-task"
	report := func(id int64, minute int, order string) core.Event {
		return progressReportEvent(task, id, minute, order, fmt.Sprintf("report %d of %s", id, order))
	}
	claimed := func(id int64, minute int, order string) core.Event {
		return workOrderStateEvent(task, id, minute, "work_order.claimed", order, core.WorkOrderClaimed)
	}
	updated := func(id int64, minute int, order string, state core.WorkOrderState) core.Event {
		return workOrderStateEvent(task, id, minute, "work_order.updated", order, state)
	}
	at := func(minute int) string {
		return formatTaskEventTime(historyEpoch.Add(time.Duration(minute) * time.Minute))
	}
	order := func(id string, state core.WorkOrderState) core.WorkOrder {
		return core.WorkOrder{ID: id, TaskID: task, State: state}
	}
	type want struct {
		total           int
		latestID        string
		latestAt        string
		closingID       string
		closingAt       string
		closingPosition int
	}
	twelve := []core.Event{claimed(1, 0, "o")}
	for i := int64(0); i < 12; i++ {
		twelve = append(twelve, report(10+i, int(i)+1, "o"))
	}
	cases := []struct {
		name   string
		events []core.Event
		orders []core.WorkOrder
		want   map[string]want
	}{
		{"no report", []core.Event{claimed(1, 0, "o")}, []core.WorkOrder{order("o", core.WorkOrderClaimed)}, map[string]want{}},
		{"one report", []core.Event{claimed(1, 0, "o"), report(2, 1, "o")}, []core.WorkOrder{order("o", core.WorkOrderClaimed)},
			map[string]want{"o": {total: 1, latestID: "2", latestAt: at(1)}}},
		{"twelve reports", twelve, []core.WorkOrder{order("o", core.WorkOrderClaimed)},
			map[string]want{"o": {total: 12, latestID: "21", latestAt: at(12)}}},
		{"two orders in one task", []core.Event{report(1, 1, "a"), report(2, 2, "b"), report(3, 3, "a")},
			[]core.WorkOrder{order("a", core.WorkOrderClaimed), order("b", core.WorkOrderClaimed)},
			map[string]want{"a": {total: 2, latestID: "3", latestAt: at(3)}, "b": {total: 1, latestID: "2", latestAt: at(2)}}},
		// The newest report is the largest (at, id): a higher ID at an
		// earlier time is older, and equal times fall to the ID.
		{"order by at then id", []core.Event{report(90, 5, "o"), report(7, 6, "o"), report(5, 6, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderClaimed)}, map[string]want{"o": {total: 3, latestID: "7", latestAt: at(6)}}},
		{"blank message is no report", []core.Event{report(1, 1, "o"), progressReportEvent(task, 2, 2, "o", "  \n\t "), progressReportEvent(task, 3, 3, "", "no order")},
			[]core.WorkOrder{order("o", core.WorkOrderClaimed)}, map[string]want{"o": {total: 1, latestID: "1", latestAt: at(1)}}},
		{"claimed order has no closing", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), report(3, 2, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderClaimed)}, map[string]want{"o": {total: 2, latestID: "3", latestAt: at(2)}}},
		{"submitted on its newest report", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), report(3, 2, "o"), updated(4, 3, "o", core.WorkOrderSubmitted)},
			[]core.WorkOrder{order("o", core.WorkOrderSubmitted)}, map[string]want{"o": {total: 2, latestID: "3", latestAt: at(2)}}},
		{"submitted with one later report", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), report(3, 2, "o"), updated(4, 3, "o", core.WorkOrderSubmitted), report(5, 4, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderSubmitted)},
			map[string]want{"o": {total: 3, latestID: "5", latestAt: at(4), closingID: "3", closingAt: at(2), closingPosition: 2}}},
		{"submitted with two later reports", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), updated(4, 3, "o", core.WorkOrderSubmitted), report(5, 4, "o"), report(6, 5, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderSubmitted)},
			map[string]want{"o": {total: 3, latestID: "6", latestAt: at(5), closingID: "2", closingAt: at(1), closingPosition: 1}}},
		{"reports only after submission", []core.Event{claimed(1, 0, "o"), updated(2, 1, "o", core.WorkOrderSubmitted), report(3, 2, "o"), report(4, 3, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderSubmitted)}, map[string]want{"o": {total: 2, latestID: "4", latestAt: at(3)}}},
		// The latest move from claimed decides, so a second submission moves
		// the closing report forward.
		{"two submissions", []core.Event{
			claimed(1, 0, "o"), report(2, 1, "o"), updated(3, 2, "o", core.WorkOrderSubmitted), report(4, 3, "o"),
			claimed(5, 4, "o"), report(6, 5, "o"), updated(7, 6, "o", core.WorkOrderSubmitted), report(8, 7, "o"),
		}, []core.WorkOrder{order("o", core.WorkOrderSubmitted)},
			map[string]want{"o": {total: 4, latestID: "8", latestAt: at(7), closingID: "6", closingAt: at(5), closingPosition: 3}}},
		{"claimed to completed", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), updated(3, 2, "o", core.WorkOrderCompleted), report(4, 3, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderCompleted)},
			map[string]want{"o": {total: 2, latestID: "4", latestAt: at(3), closingID: "2", closingAt: at(1), closingPosition: 1}}},
		// A move from submitted to completed is no new boundary.
		{"submitted then completed", []core.Event{
			claimed(1, 0, "o"), report(2, 1, "o"), updated(3, 2, "o", core.WorkOrderSubmitted), report(4, 3, "o"),
			updated(5, 4, "o", core.WorkOrderCompleted), report(6, 5, "o"),
		}, []core.WorkOrder{order("o", core.WorkOrderCompleted)},
			map[string]want{"o": {total: 3, latestID: "6", latestAt: at(5), closingID: "2", closingAt: at(1), closingPosition: 1}}},
		// The current state decides whether a closing report shows: an
		// order claimed again after a submission has none.
		{"claimed again after a submission", []core.Event{claimed(1, 0, "o"), report(2, 1, "o"), updated(3, 2, "o", core.WorkOrderSubmitted), report(4, 3, "o")},
			[]core.WorkOrder{order("o", core.WorkOrderClaimed)}, map[string]want{"o": {total: 2, latestID: "4", latestAt: at(3)}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveTaskDetailSummaries(tc.events, nil, tc.orders).ProgressReports
			flat := map[string]want{}
			for id, entry := range got {
				w := want{total: entry.Total, latestID: entry.LatestEventID, latestAt: entry.LatestAt}
				if entry.Closing != nil {
					w.closingID, w.closingAt, w.closingPosition = entry.Closing.EventID, entry.Closing.At, entry.Closing.Position
					if entry.closing == nil || formatTaskEventID(entry.closing.ID) != entry.Closing.EventID {
						t.Fatalf("closing source event does not match %s", entry.Closing.EventID)
					}
				}
				flat[id] = w
			}
			if !reflect.DeepEqual(flat, tc.want) {
				t.Fatalf("progress reports\n got %+v\nwant %+v", flat, tc.want)
			}
		})
	}
}

// progressReportStore serves the ledger store's events with the task's work
// orders, so the route and the bounded view see the same orders.
type progressReportStore struct {
	*ledgerStore
	orders []core.WorkOrder
}

func (s *progressReportStore) ListTaskWorkOrders(_ context.Context, taskID string) ([]core.WorkOrder, error) {
	var orders []core.WorkOrder
	for _, order := range s.orders {
		if order.TaskID == taskID {
			orders = append(orders, order)
		}
	}
	return orders, nil
}

type progressReportPageJSON struct {
	Reports  []map[string]any `json:"reports"`
	HasOlder bool             `json:"has_older"`
}

func TestTaskProgressReportsRoute(t *testing.T) {
	const (
		task       = "reports-task"
		otherTask  = "other-task"
		orderID    = "reports-task-implement-1"
		quietOrder = "reports-task-review-1-seat-1"
		closedID   = "reports-task-verify-1"
		foreignID  = "other-task-implement-1"
		readerB    = "tok-b"
		bigBase    = int64(1) << 60
	)
	ledger := newLedgerStore(t, task, otherTask)
	st := &progressReportStore{ledgerStore: ledger, orders: []core.WorkOrder{
		{ID: orderID, TaskID: task, State: core.WorkOrderClaimed},
		{ID: quietOrder, TaskID: task, State: core.WorkOrderClaimed},
		{ID: closedID, TaskID: task, State: core.WorkOrderSubmitted},
		{ID: foreignID, TaskID: otherTask, State: core.WorkOrderClaimed},
	}}
	// Twelve reports of one order. IDs above 2^53 keep their digits. Reports
	// 3 and 4 share one time, so their order falls to the ID. A blank report
	// and another order's reports sit between them.
	long := strings.Repeat("é", taskSummaryTextMaxBytes) // 2 bytes a rune, over the cut
	var ids []string
	for i := 0; i < 12; i++ {
		minute := i
		if i == 3 {
			minute = 2
		}
		message := fmt.Sprintf("report %d", i+1)
		if i == 0 {
			message = long
		}
		if i == 5 {
			message = "Rotate " + rawRowToken + " and " + rawRowAppKey
		}
		id := bigBase + int64(i)*10
		ledger.commit(progressReportEvent(task, id, minute, orderID, message))
		ids = append(ids, formatTaskEventID(id))
	}
	blankID := bigBase + 1
	ledger.commit(progressReportEvent(task, blankID, 4, orderID, "   "))
	otherReportID := bigBase + 3
	ledger.commit(progressReportEvent(task, otherReportID, 4, closedID, "another order"))
	// The submitted order sent its closing report, then one later post; its
	// closing report holds a secret.
	ledger.commit(
		workOrderStateEvent(task, bigBase+500, 30, "work_order.claimed", closedID, core.WorkOrderClaimed),
		progressReportEvent(task, bigBase+501, 31, closedID, "closing "+rawRowToken+" "+rawRowAppKey),
		workOrderStateEvent(task, bigBase+502, 32, "work_order.updated", closedID, core.WorkOrderSubmitted),
		progressReportEvent(task, bigBase+503, 33, closedID, "posted after submission"),
		progressReportEvent(otherTask, bigBase+900, 1, foreignID, "foreign report"),
	)
	h := newHistoryHarness(t, st)
	h.srv.WorkOrders = &workorder.Service{Store: st, RedactionSecrets: readSecretSource{values: []string{rawRowAppKey}}}
	h.srv.Credentials = staticCredentialVerifier{
		historyTokenA: {ID: "pat_a", OwnerUserID: "usr_a", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		readerB:       {ID: "pat_b", OwnerUserID: "usr_b", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	read := func(query string) (progressReportPageJSON, int, string) {
		t.Helper()
		response := h.get(historyTokenA, "/v1/tasks/"+task+"/progress-reports"+query)
		var page progressReportPageJSON
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d Cache-Control=%q", query, response.Code, response.Header().Get("Cache-Control"))
		}
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if page.Reports == nil {
				t.Fatalf("%s reports is null", query)
			}
		}
		return page, response.Code, response.Body.String()
	}
	pageIDs := func(page progressReportPageJSON) []string {
		var got []string
		for _, report := range page.Reports {
			got = append(got, report["event_id"].(string))
			if len(report) != 3 {
				t.Fatalf("report fields %v", report)
			}
		}
		return got
	}
	newest := func(from, to int) []string { // ids[to-1] down to ids[from]
		var want []string
		for i := to - 1; i >= from; i-- {
			want = append(want, ids[i])
		}
		return want
	}

	pages := []struct {
		name      string
		query     string
		want      []string
		hasOlder  bool
		firstText string
	}{
		{"default first page", "?work_order_id=" + orderID, newest(2, 12), true, "report 12"},
		{"explicit limit", "?work_order_id=" + orderID + "&limit=3", newest(9, 12), true, "report 12"},
		{"limit one", "?work_order_id=" + orderID + "&limit=1", newest(11, 12), true, "report 12"},
		{"before page", "?work_order_id=" + orderID + "&before=" + ids[9] + "&limit=5", newest(4, 9), true, "report 9"},
		// Report 4 shares report 3's time and has the larger ID, so the
		// anchor at report 4 excludes it by tuple and keeps report 3.
		{"tuple tie", "?work_order_id=" + orderID + "&before=" + ids[3] + "&limit=1", newest(2, 3), true, "report 3"},
		{"last page", "?work_order_id=" + orderID + "&before=" + ids[2], newest(0, 2), false, "report 2"},
		{"empty page", "?work_order_id=" + orderID + "&before=" + ids[0], nil, false, ""},
		{"order without reports", "?work_order_id=" + quietOrder, nil, false, ""},
	}
	for _, tc := range pages {
		page, code, body := read(tc.query)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.name, code, body)
		}
		if got := pageIDs(page); !reflect.DeepEqual(got, tc.want) || page.HasOlder != tc.hasOlder {
			t.Fatalf("%s: ids %v has_older %v, want %v %v", tc.name, got, page.HasOlder, tc.want, tc.hasOlder)
		}
		if tc.firstText != "" && page.Reports[0]["text"] != tc.firstText {
			t.Fatalf("%s: first text %q", tc.name, page.Reports[0]["text"])
		}
		if strings.Contains(body, "another order") || strings.Contains(body, "foreign report") {
			t.Fatalf("%s: page holds another order's report", tc.name)
		}
	}

	// The text over the cut ends at a rune boundary with no marker, and the
	// stored secret is redacted.
	page, _, body := read("?work_order_id=" + orderID + "&before=" + ids[1])
	text := page.Reports[0]["text"].(string)
	if len(text) > taskSummaryTextMaxBytes || len(text) < taskSummaryTextMaxBytes-1 || !utf8.ValidString(text) || !strings.HasPrefix(long, text) {
		t.Fatalf("cut text: %d bytes", len(text))
	}
	if strings.Contains(body, "truncated") {
		t.Fatal("a report carries a cut marker")
	}
	page, _, body = read("?work_order_id=" + orderID + "&before=" + ids[6] + "&limit=1")
	requireNoRawRowSecret(t, "progress report page", body)
	if page.Reports[0]["text"] != "Rotate [REDACTED:pattern] and [REDACTED:exact]" {
		t.Fatalf("redacted report: %q", page.Reports[0]["text"])
	}

	// The bounded view counts the reports and serves the closing report with
	// the text the route serves. No report text rides on its events.
	detail, response := h.bounded(task)
	requireNoRawRowSecret(t, "bounded detail", response.Body.String())
	var summaries struct {
		ProgressReports map[string]struct {
			Total         int            `json:"total"`
			LatestEventID string         `json:"latest_event_id"`
			Closing       map[string]any `json:"closing"`
		} `json:"progress_reports"`
	}
	if err := json.Unmarshal(detail.Raw["summaries"], &summaries); err != nil {
		t.Fatal(err)
	}
	if entry := summaries.ProgressReports[orderID]; entry.Total != 12 || entry.LatestEventID != ids[11] || entry.Closing != nil {
		t.Fatalf("claimed order entry %+v", entry)
	}
	if _, ok := summaries.ProgressReports[quietOrder]; ok {
		t.Fatal("an order with no report has an entry")
	}
	closing := summaries.ProgressReports[closedID].Closing
	if summaries.ProgressReports[closedID].Total != 3 || closing == nil || len(closing) != 4 || closing["event_id"] != formatTaskEventID(bigBase+501) || closing["position"] != float64(2) {
		t.Fatalf("closing entry %+v", summaries.ProgressReports[closedID])
	}
	closingPage, code, _ := read("?work_order_id=" + closedID + "&before=" + formatTaskEventID(bigBase+503) + "&limit=1")
	if code != http.StatusOK || len(closingPage.Reports) != 1 || closingPage.Reports[0]["text"] != closing["text"] || closing["text"] != "closing [REDACTED:pattern] [REDACTED:exact]" {
		t.Fatalf("closing text %q, route %+v", closing["text"], closingPage.Reports)
	}
	for _, event := range detail.Events {
		if event.Kind == progressReportedEventKind {
			t.Fatal("the bounded event page holds a progress report")
		}
	}

	// Every refusal the handler writes carries no-store. The route group's
	// capability check answers a reader without the capability before the
	// handler runs, so that row expects no header from the handler.
	refusals := []struct {
		name    string
		token   string
		path    string
		code    int
		noStore bool
	}{
		{"missing task", historyTokenA, "/v1/tasks/missing-task/progress-reports?work_order_id=" + orderID, http.StatusNotFound, true},
		{"order of another task", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + foreignID, http.StatusNotFound, true},
		{"unknown order", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=nope", http.StatusNotFound, true},
		{"missing order", historyTokenA, "/v1/tasks/" + task + "/progress-reports", http.StatusBadRequest, true},
		{"blank order", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=%20", http.StatusBadRequest, true},
		{"repeated order", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&work_order_id=" + orderID, http.StatusBadRequest, true},
		{"limit zero", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&limit=0", http.StatusBadRequest, true},
		{"limit eleven", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&limit=11", http.StatusBadRequest, true},
		{"limit text", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&limit=ten", http.StatusBadRequest, true},
		{"limit repeated", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&limit=1&limit=2", http.StatusBadRequest, true},
		{"before unknown", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=999", http.StatusBadRequest, true},
		{"before empty", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=", http.StatusBadRequest, true},
		{"before another order's report", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=" + formatTaskEventID(otherReportID), http.StatusBadRequest, true},
		{"before a blank report", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=" + formatTaskEventID(blankID), http.StatusBadRequest, true},
		{"before repeated", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=" + ids[5] + "&before=" + ids[4], http.StatusBadRequest, true},
		// URL.Query drops a pair it cannot decode, so each of these would
		// otherwise read as absent; a foreign order still answers 404 first.
		{"order malformed escape", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=%ZZ", http.StatusBadRequest, true},
		{"order malformed escape beside a valid order", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&work_order_id=%ZZ", http.StatusBadRequest, true},
		{"limit malformed escape", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&limit=%ZZ", http.StatusBadRequest, true},
		{"before malformed escape", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID + "&before=%ZZ", http.StatusBadRequest, true},
		{"order of another task beside a malformed limit", historyTokenA, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + foreignID + "&limit=%ZZ", http.StatusNotFound, true},
		// A reader without the workspace capability gets the workspace 404
		// and no report text.
		{"reader without the capability", readerB, "/v1/tasks/" + task + "/progress-reports?work_order_id=" + orderID, http.StatusNotFound, false},
	}
	for _, tc := range refusals {
		response := h.get(tc.token, tc.path)
		if response.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.name, response.Code, response.Body.String())
		}
		if got := response.Header().Get("Cache-Control"); tc.noStore && got != "no-store" {
			t.Fatalf("%s: Cache-Control=%q", tc.name, got)
		}
		if strings.Contains(response.Body.String(), "report 1") || strings.Contains(response.Body.String(), "foreign report") {
			t.Fatalf("%s: refusal serves report text", tc.name)
		}
	}
	if response := h.get(readerB, "/v1/tasks/"+task+"/progress-reports?work_order_id="+orderID); !strings.Contains(response.Body.String(), "workspace_not_found") {
		t.Fatalf("reader without the capability: %s", response.Body.String())
	}

	// A failed secret read fails the route closed and serves no text.
	h.srv.WorkOrders = &workorder.Service{Store: st, RedactionSecrets: readSecretSource{err: fmt.Errorf("secret store down")}}
	if _, code, body := read("?work_order_id=" + orderID); code != http.StatusInternalServerError || strings.Contains(body, "report") {
		t.Fatalf("redaction failure: %d %s", code, body)
	}
	if response := h.get(historyTokenA, "/v1/tasks/"+task+"/activity?view=bounded"); response.Code != http.StatusInternalServerError {
		t.Fatalf("bounded detail with a closing report and no redaction: %d", response.Code)
	}
}
