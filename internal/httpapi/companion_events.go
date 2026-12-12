package httpapi

import (
	"net/http"
	"strconv"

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
	query := r.URL.Query()
	limit := store.CompanionEventDefaultLimit
	if raw, present := query["limit"]; present {
		parsed, err := strconv.Atoi(firstValue(raw))
		if len(raw) != 1 || err != nil || parsed <= 0 || strconv.Itoa(parsed) != raw[0] {
			writeCompanionValidation(w, "limit", "limit must be a positive whole number")
			return
		}
		limit = min(parsed, store.CompanionEventMaxLimit)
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

func firstValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}
