package httpapi

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// listCompanionEvents is GET /v1/workspaces/{workspace_id}/companions/events
// for the authenticated companion only: its permitted events strictly after
// the decimal cursor, ascending, with next_cursor. limit defaults to 50 and
// is capped at 200; a malformed or future cursor is 400 invalid_cursor
// (req-companion-connections AC-4.3; component-companions, State and
// failure).
func (s *Server) listCompanionEvents(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	connection, ok := companionFromContext(r.Context())
	if !ok {
		writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// A query that does not decode is refused, never read as absent
	// parameters: a lost cursor would replay the feed from its start.
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil {
		if _, err := url.QueryUnescape(rawQueryValue(r.URL.RawQuery, "after")); err != nil {
			writeCompanionError(w, http.StatusBadRequest, "invalid_cursor")
			return
		}
		writeCompanionValidation(w, "limit", "limit must be a positive whole number")
		return
	}
	limit := store.CompanionEventDefaultLimit
	if raw, present := query["limit"]; present {
		parsed, ok := companionLimit(raw)
		if !ok {
			writeCompanionValidation(w, "limit", "limit must be a positive whole number")
			return
		}
		limit = parsed
	}
	after := ""
	if raw, present := query["after"]; present {
		if len(raw) != 1 {
			writeCompanionError(w, http.StatusBadRequest, "invalid_cursor")
			return
		}
		after = raw[0]
	}
	page, err := service.Events(r.Context(), connection.WorkspaceID, connection.ID, after, limit)
	if err != nil {
		writeCompanionFailure(w, r, "events read", err)
		return
	}
	if page.Events == nil {
		page.Events = []companions.WireEvent{}
	}
	writeJSON(w, http.StatusOK, page)
}

// companionLimit reads one canonical positive decimal limit and caps it at
// 200, also when it exceeds the int range.
func companionLimit(values []string) (int, bool) {
	if len(values) != 1 {
		return 0, false
	}
	raw := values[0]
	if raw == "" || raw[0] == '0' || strings.TrimLeft(raw, "0123456789") != "" {
		return 0, false
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		// Only a range error remains for canonical digits: the value is a
		// positive whole number above the cap.
		return store.CompanionEventMaxLimit, true
	}
	return min(parsed, store.CompanionEventMaxLimit), true
}

// rawQueryValue returns the raw, still escaped value of the first name=
// pair of a query.
func rawQueryValue(rawQuery, name string) string {
	for _, pair := range strings.Split(rawQuery, "&") {
		if key, value, _ := strings.Cut(pair, "="); key == name {
			return value
		}
	}
	return ""
}
