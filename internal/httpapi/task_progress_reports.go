package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Progress report counts and pages (component-web-task-surfaces invariants 74
// and 75; req-operator-next-action AC-7.8). Each report_progress call appends
// one work_order.progress_reported event; the order's progress field keeps the
// latest text only. The bounded detail read folds the complete ledger into a
// count per order, and GET /v1/tasks/{id}/progress-reports serves one order's
// earlier reports a page at a time.

const (
	progressReportedEventKind = "work_order.progress_reported"
	// progressReportPageLimit is the largest and the default page size.
	progressReportPageLimit = 10
)

// taskProgressReportSummary is one order's entry in summaries.progress_reports.
type taskProgressReportSummary struct {
	Total         int                        `json:"total"`
	LatestEventID string                     `json:"latest_event_id"`
	LatestAt      string                     `json:"latest_at"`
	Closing       *taskProgressReportClosing `json:"closing,omitempty"`
	// closing is the source event of Closing. The server renders its text
	// through the route's renderer before the response goes out.
	closing *core.Event
}

// taskProgressReportClosing is the last report an order sent before it moved
// from claimed to submitted or completed, when that report is not its newest.
type taskProgressReportClosing struct {
	EventID  string `json:"event_id"`
	At       string `json:"at"`
	Position int    `json:"position"`
	Text     string `json:"text"`
}

// taskProgressReport is one report of a page.
type taskProgressReport struct {
	EventID string `json:"event_id"`
	At      string `json:"at"`
	Text    string `json:"text"`
}

type taskProgressReportPage struct {
	Reports  []taskProgressReport `json:"reports"`
	HasOlder bool                 `json:"has_older"`
}

// progressReportOrder returns the order a work_order.progress_reported event
// names, and false for an event that is not a report: another kind, a payload
// that does not decode, or a blank message. The count and the pages read this
// one rule, so a page never holds an event the count left out.
func progressReportOrder(event core.Event) (string, bool) {
	if event.Kind != progressReportedEventKind {
		return "", false
	}
	var payload struct {
		WorkOrderID string `json:"work_order_id"`
		Message     string `json:"message"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil || payload.WorkOrderID == "" || strings.TrimSpace(payload.Message) == "" {
		return "", false
	}
	return payload.WorkOrderID, true
}

// workOrderLifecycleState returns the order ID and state that a
// work_order.claimed or work_order.updated payload records.
func workOrderLifecycleState(event core.Event) (string, core.WorkOrderState, bool) {
	if event.Kind != "work_order.claimed" && event.Kind != "work_order.updated" {
		return "", "", false
	}
	var payload struct {
		ID    string              `json:"id"`
		State core.WorkOrderState `json:"state"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil || payload.ID == "" || payload.State == "" {
		return "", "", false
	}
	return payload.ID, payload.State, true
}

func workOrderConcluded(state core.WorkOrderState) bool {
	return state == core.WorkOrderSubmitted || state == core.WorkOrderCompleted
}

// foldProgressReports folds the ledger, already in (at, id) order, into one
// entry per order that sent a report (invariant 74). For an order now in state
// submitted or completed, the closing report is its newest report older than
// the latest work_order.updated event that moved it from claimed to submitted
// or completed. A later move from submitted to completed is no new boundary.
func foldProgressReports(ordered []core.Event, orders []core.WorkOrder) map[string]*taskProgressReportSummary {
	type fold struct {
		total        int
		latest       *core.Event
		closing      *core.Event
		closingIndex int
	}
	folds := map[string]*fold{}
	states := map[string]core.WorkOrderState{}
	for i := range ordered {
		event := &ordered[i]
		if orderID, ok := progressReportOrder(*event); ok {
			entry := folds[orderID]
			if entry == nil {
				entry = &fold{}
				folds[orderID] = entry
			}
			entry.total++
			entry.latest = event
			continue
		}
		orderID, state, ok := workOrderLifecycleState(*event)
		if !ok {
			continue
		}
		if event.Kind == "work_order.updated" && states[orderID] == core.WorkOrderClaimed && workOrderConcluded(state) {
			// The newest report so far is the newest report older than this
			// move; an order with no report yet has no closing report.
			entry := folds[orderID]
			if entry == nil {
				entry = &fold{}
				folds[orderID] = entry
			}
			entry.closing, entry.closingIndex = entry.latest, entry.total
		}
		states[orderID] = state
	}
	current := make(map[string]core.WorkOrderState, len(orders))
	for _, order := range orders {
		current[order.ID] = order.State
	}
	summaries := map[string]*taskProgressReportSummary{}
	for orderID, entry := range folds {
		if entry.total == 0 {
			continue
		}
		summary := &taskProgressReportSummary{
			Total:         entry.total,
			LatestEventID: formatTaskEventID(entry.latest.ID),
			LatestAt:      formatTaskEventTime(entry.latest.At),
		}
		state, known := current[orderID]
		if !known {
			state = states[orderID]
		}
		if workOrderConcluded(state) && entry.closing != nil && entry.closing.ID != entry.latest.ID {
			summary.closing = entry.closing
			summary.Closing = &taskProgressReportClosing{
				EventID:  formatTaskEventID(entry.closing.ID),
				At:       formatTaskEventTime(entry.closing.At),
				Position: entry.closingIndex,
			}
		}
		summaries[orderID] = summary
	}
	return summaries
}

// renderProgressReportText is the text both report surfaces serve: the event
// passes the read redaction that listEvents applies, and its message is then
// cut at a rune boundary (invariants 25 and 74; req-security-boundaries
// REQ-5). The stored event is never rewritten.
func renderProgressReportText(event core.Event, redactor *redact.Redactor) (string, error) {
	served, err := redactEventForRead(event, redactor)
	if err != nil {
		return "", fmt.Errorf("event %d: %w", event.ID, err)
	}
	var payload struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(served.Payload, &payload); err != nil {
		return "", fmt.Errorf("event %d: decode progress report: %w", event.ID, err)
	}
	text, _ := truncateSummaryText(payload.Message)
	return text, nil
}

// renderProgressReportClosings fills the text of every closing report in the
// bounded view's summary. It uses the redactor that the request already built,
// so the page reads the stored secrets once. A failed redaction fails the
// read.
func (s *Server) renderProgressReportClosings(ctx context.Context, reports map[string]*taskProgressReportSummary) error {
	var redactor *redact.Redactor
	for _, summary := range reports {
		if summary.closing == nil {
			continue
		}
		if redactor == nil {
			var err error
			if redactor, err = s.requestRedactor(ctx); err != nil {
				return err
			}
		}
		text, err := renderProgressReportText(*summary.closing, redactor)
		if err != nil {
			return err
		}
		summary.Closing.Text = text
	}
	return nil
}

// singleQueryValue returns the one value of a query parameter. present is
// false when the parameter is absent, and ok is false when it repeats.
func singleQueryValue(r *http.Request, name string) (value string, present, ok bool) {
	values, present := r.URL.Query()[name]
	if !present {
		return "", false, true
	}
	if len(values) != 1 {
		return "", true, false
	}
	return values[0], true, true
}

// getTaskProgressReports serves one order's reports newest first by (at, id)
// (component-web-task-surfaces invariant 74; req-operator-next-action AC-7.8).
// A missing task and an order that is not the task's answer the same 404. A
// missing work_order_id, a before that names no report of the order, and a
// limit out of range answer 400. The read needs the capability the task
// detail read needs, and the route group checks it. Every answer the handler
// writes, a refusal or a failure as well as a page, carries no-store.
func (s *Server) getTaskProgressReports(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	orderID, _, ok := singleQueryValue(r, "work_order_id")
	if !ok || strings.TrimSpace(orderID) == "" {
		http.Error(w, "work_order_id must name one work order of the task", http.StatusBadRequest)
		return
	}
	orders, err := s.Store.ListTaskWorkOrders(store.WithWorkspace(r.Context(), task.Workspace), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	found := false
	for _, order := range orders {
		found = found || (order.ID == orderID && order.TaskID == id)
	}
	if !found {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}
	// URL.Query drops a pair it cannot decode, so a malformed limit or before
	// would read as absent. An undecodable work_order_id already reads as
	// missing and answers 400 above; any other one answers 400 here, after the
	// task and order checks.
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		http.Error(w, "the query must hold valid percent-encoded values", http.StatusBadRequest)
		return
	}
	limit := progressReportPageLimit
	if text, present, ok := singleQueryValue(r, "limit"); !ok {
		http.Error(w, "limit must be one integer from 1 to 10", http.StatusBadRequest)
		return
	} else if present {
		value, err := strconv.Atoi(text)
		if err != nil || value < 1 || value > progressReportPageLimit {
			http.Error(w, "limit must be one integer from 1 to 10", http.StatusBadRequest)
			return
		}
		limit = value
	}
	before, beforePresent, ok := singleQueryValue(r, "before")
	if !ok {
		http.Error(w, "before must name one progress report of the work order", http.StatusBadRequest)
		return
	}
	events, err := s.Store.ListEvents(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// Only the order's nonblank reports are sorted, oldest first by (at, id),
	// before any paging.
	var eligible []core.Event
	for _, event := range events {
		if reportOrder, ok := progressReportOrder(event); ok && reportOrder == orderID {
			eligible = append(eligible, event)
		}
	}
	reports := sortedTaskEvents(eligible)
	end := len(reports)
	if beforePresent {
		anchor := -1
		for index, event := range reports {
			if formatTaskEventID(event.ID) == before {
				anchor = index
				break
			}
		}
		if anchor < 0 {
			http.Error(w, "before must name one progress report of the work order", http.StatusBadRequest)
			return
		}
		// The page holds only reports older than the anchor in (at, id)
		// order, never by ID alone.
		end = anchor
	}
	start := max(0, end-limit)
	page := taskProgressReportPage{Reports: []taskProgressReport{}, HasOlder: start > 0}
	if end > start {
		redactor, err := s.mcpReadRedactor(r.Context())
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		for index := end - 1; index >= start; index-- {
			event := reports[index]
			text, err := renderProgressReportText(event, redactor)
			if err != nil {
				writeStoreFailure(w, r, err)
				return
			}
			page.Reports = append(page.Reports, taskProgressReport{
				EventID: formatTaskEventID(event.ID),
				At:      formatTaskEventTime(event.At),
				Text:    text,
			})
		}
	}
	writeJSON(w, http.StatusOK, page)
}
