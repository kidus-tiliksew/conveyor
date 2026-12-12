package httpapi

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestCompanionEventsFeed proves the cursor feed: ascending order strictly
// after the cursor, filtering to subscribed types, the default limit and the
// cap, next_cursor, an empty page that keeps the cursor, the E record keys,
// and the refusals (req-companion-connections AC-4.3; component-companions,
// State and failure).
func TestCompanionEventsFeed(t *testing.T) {
	h := newCompanionHarness(t)
	_, token := h.create(`{"name":"Feed","subscribed_event_types":["work_order.claimable"]}`)
	for i := range 330 {
		eventType := store.CompanionEventWorkOrderClaimable
		if i%3 == 2 {
			eventType = store.CompanionEventGateResolved
		}
		if _, err := h.st.AppendCompanionEvent(h.ctx, "alpha", store.CompanionEventInput{EventID: "evt-" + strconv.Itoa(i), EventType: eventType, Payload: store.CompanionEventPayload{TaskID: "task-" + strconv.Itoa(i), WorkOrderID: "order-" + strconv.Itoa(i), Stage: "implement"}}); err != nil {
			t.Fatal(err)
		}
	}
	first := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit=10", "")
	requireKeys(t, "feed envelope", first, "events", "next_cursor")
	events := first["events"].([]any)
	if len(events) != 10 {
		t.Fatalf("a page of 10 holds %d", len(events))
	}
	requireKeys(t, "event", events[0].(map[string]any), "event_id", "seq", "event_type", "workspace_id", "occurred_at", "payload")
	last := -1.0
	for _, raw := range events {
		event := raw.(map[string]any)
		if event["event_type"] != store.CompanionEventWorkOrderClaimable || event["seq"].(float64) <= last {
			t.Fatalf("the page is not ascending or not filtered: %v", events)
		}
		last = event["seq"].(float64)
	}
	if first["next_cursor"] != strconv.Itoa(int(last)) {
		t.Fatalf("next_cursor = %v, want %v", first["next_cursor"], last)
	}
	// The default limit is 50 and the cap 200; 220 subscribed events exist.
	capped := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit=500", "")
	if got := len(capped["events"].([]any)); got != 200 {
		t.Fatalf("a limit above the cap returned %d", got)
	}
	if got := len(h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit=9223372036854775808", "")["events"].([]any)); got != 200 {
		t.Fatalf("a limit above the int range returned %d", got)
	}
	if got := len(h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")["events"].([]any)); got != 50 {
		t.Fatalf("the default page = %d", got)
	}
	all := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit=200&after="+capped["next_cursor"].(string), "")
	if got := len(all["events"].([]any)); got != 20 {
		t.Fatalf("the rest of the subscribed events = %d", got)
	}
	// Strictly after the cursor, and an empty page at the end.
	next := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit=10&after="+first["next_cursor"].(string), "")
	if seq := next["events"].([]any)[0].(map[string]any)["seq"].(float64); seq <= last {
		t.Fatalf("the next page starts at %v, not after %v", seq, last)
	}
	end := h.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events?after="+all["next_cursor"].(string), "")
	if len(end["events"].([]any)) != 0 || end["events"] == nil || end["next_cursor"] != all["next_cursor"] || all["next_cursor"] == "0" {
		t.Fatalf("the end page = %v, want next_cursor %v", end, all["next_cursor"])
	}
	for _, cursor := range []string{"abc", "-1", "01", "1.5", "99999", "%zz"} {
		h.wantError(http.StatusBadRequest, "invalid_cursor", token, http.MethodGet, "/v1/workspaces/alpha/companions/events?after="+cursor, "")
	}
	for _, query := range []string{"after=1&after=%zz", "%61fter=%zz", "limit=5&after=%zz"} {
		h.wantError(http.StatusBadRequest, "invalid_cursor", token, http.MethodGet, "/v1/workspaces/alpha/companions/events?"+query, "")
	}
	for _, limit := range []string{"0", "-3", "ten", "1.0", "", "%zz", "007"} {
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", token, http.MethodGet, "/v1/workspaces/alpha/companions/events?limit="+limit, "")
	}
	h.wantError(http.StatusUnauthorized, "unauthorized", h.tokens["viewer"], http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
}
