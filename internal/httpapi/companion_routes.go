package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Companion REST routes (component-companions v2, Public surfaces;
// req-companion-connections AC-1.1 to AC-1.4, AC-2.1, AC-3.1 to AC-3.3,
// AC-4.3). Every body these handlers write follows the approved plan's Wire
// contract: a JSON refusal is {"error":"<code>","message":"<sentence>"}, a
// validation refusal adds "fields", and no answer holds a submitted token, a
// signing secret, ciphertext, a raw network error, or a request body. A
// store failure while a Companion token is verified answers the plain-text
// 500 of the credential guards. Refusals that the existing human guards
// write keep their own bodies.

// companionBodyLimit bounds one request body. A 200-agent roster at the
// field limits fits inside it. A larger body answers 413 body_too_large and
// stores nothing (component-http-api invariant 17).
const companionBodyLimit = 4 << 20

// errCompanionInvalidJSON is a body that is not one JSON object.
var errCompanionInvalidJSON = errors.New("request body is not a JSON object")

type companionFieldMessage struct {
	Field   string `json:"field"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

func writeCompanionValidation(w http.ResponseWriter, field, message string) {
	writeCompanionFieldRefusal(w, companionFieldMessage{Field: field, Message: message})
}

// writeCompanionFieldRefusal answers 422 with one field entry. The entry's
// code is present only when the refusal has one (DEC-255).
func writeCompanionFieldRefusal(w http.ResponseWriter, entry companionFieldMessage) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "validation_failed", "message": companionRefusalMessages["validation_failed"], "fields": []companionFieldMessage{entry}})
}

// readCompanionObject reads a body that is empty or one JSON object and
// returns its members. An empty body is an empty object.
func readCompanionObject(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	// The shared bounded read refuses a declared Content-Length over the
	// bound before reading, and any longer body once it passes the bound,
	// with errBodyTooLarge; writeCompanionFailure answers it with 413.
	raw, err := readBoundedBody(w, r, companionBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		return nil, err
	}
	if err != nil {
		return nil, errCompanionInvalidJSON
	}
	// Invalid UTF-8 is refused before JSON decoding, which would replace
	// each invalid byte with U+FFFD and count it as a character (approved
	// plan, Validation and encryption). The refusal writes nothing.
	if !utf8.Valid(raw) {
		return nil, &companions.FieldError{Field: "request", Message: invalidTextMessage}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var object map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, errCompanionInvalidJSON
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errCompanionInvalidJSON
	}
	return object, nil
}

// requireCompanionFields refuses a member outside allowed.
// The refusal names the fixed field "request", never the submitted member
// name, so a value sent as a name is never echoed.
func requireCompanionFields(object map[string]json.RawMessage, allowed ...string) error {
	for name := range object {
		known := false
		for _, candidate := range allowed {
			known = known || candidate == name
		}
		if !known {
			return &companions.FieldError{Field: "request", Message: "the request holds a field that is not part of it"}
		}
	}
	return nil
}

// carriesCompanionSecret reports whether a PATCH answer returns a newly
// minted signing secret, so it stays out of response compression.
func carriesCompanionSecret(code int, _ http.Header, v any) bool {
	body, ok := v.(map[string]any)
	if !ok || code < 200 || code > 299 {
		return false
	}
	_, secret := body["webhook_secret"]
	return secret
}

func isJSONNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// invalidTextMessage explains a refusal of text that is not valid UTF-8.
const invalidTextMessage = "the text must be valid UTF-8 without unpaired surrogate escapes"

// pairedEscapes reports whether every \u escape in the raw JSON value names
// a Unicode scalar value: a high-surrogate escape must be followed at once
// by a low-surrogate escape, and a low-surrogate escape must not stand
// alone. Every other escape is skipped whole, so an escaped backslash never
// starts an escape. JSON decoding would replace an unpaired surrogate with
// U+FFFD; this check refuses it instead of counting replacement characters
// (approved plan, Validation and encryption: "Reject invalid UTF-8 rather
// than count replacement characters"). Literal and escaped U+FFFD stay
// valid.
func pairedEscapes(raw json.RawMessage) bool {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		if i+1 >= len(raw) {
			return false
		}
		if raw[i+1] != 'u' {
			i++
			continue
		}
		code, ok := escapeCode(raw, i)
		if !ok {
			return false
		}
		i += 5
		switch {
		case code >= 0xDC00 && code <= 0xDFFF:
			return false
		case code >= 0xD800 && code <= 0xDBFF:
			low, ok := escapeCode(raw, i+1)
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}

// escapeCode reads the \uXXXX escape that starts at raw[at].
func escapeCode(raw []byte, at int) (rune, bool) {
	if at+6 > len(raw) || raw[at] != '\\' || raw[at+1] != 'u' {
		return 0, false
	}
	var code rune
	for _, c := range raw[at+2 : at+6] {
		var digit byte
		switch {
		case c >= '0' && c <= '9':
			digit = c - '0'
		case c >= 'a' && c <= 'f':
			digit = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			digit = c - 'A' + 10
		default:
			return 0, false
		}
		code = code<<4 | rune(digit)
	}
	return code, true
}

func companionString(object map[string]json.RawMessage, field string) (string, bool, error) {
	raw, ok := object[field]
	if !ok {
		return "", false, nil
	}
	var value string
	if isJSONNull(raw) || json.Unmarshal(raw, &value) != nil {
		return "", true, &companions.FieldError{Field: field, Message: "the field must be a string"}
	}
	if !pairedEscapes(raw) {
		return "", true, &companions.FieldError{Field: field, Message: invalidTextMessage}
	}
	return value, true, nil
}

func companionStrings(object map[string]json.RawMessage, field string) ([]string, bool, error) {
	raw, ok := object[field]
	if !ok {
		return nil, false, nil
	}
	var values []string
	if isJSONNull(raw) || json.Unmarshal(raw, &values) != nil {
		return nil, true, &companions.FieldError{Field: field, Message: "the field must be an array of strings"}
	}
	if !pairedEscapes(raw) {
		return nil, true, &companions.FieldError{Field: field, Message: invalidTextMessage}
	}
	if values == nil {
		values = []string{}
	}
	return values, true, nil
}

// companionWebhookURL reads webhook_url: a string, or null for none.
func companionWebhookURL(object map[string]json.RawMessage) (string, bool, error) {
	raw, ok := object["webhook_url"]
	if !ok {
		return "", false, nil
	}
	if isJSONNull(raw) {
		return "", true, nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", true, &companions.FieldError{Field: "webhook_url", Message: "the field must be a string or null"}
	}
	if !pairedEscapes(raw) {
		return "", true, &companions.FieldError{Field: "webhook_url", Message: invalidTextMessage}
	}
	return value, true, nil
}

// writeCompanionFailure maps a refusal to its wire answer. Anything that is
// not a named refusal is a backend failure: logged redacted, answered 500.
func writeCompanionFailure(w http.ResponseWriter, r *http.Request, what string, err error) {
	var field *companions.FieldError
	switch {
	case errors.Is(err, errBodyTooLarge):
		writeCompanionError(w, http.StatusRequestEntityTooLarge, "body_too_large")
	case errors.Is(err, errCompanionInvalidJSON):
		writeCompanionError(w, http.StatusBadRequest, "invalid_request")
	case errors.As(err, &field):
		writeCompanionFieldRefusal(w, companionFieldMessage{Field: field.Field, Message: field.Message, Code: field.Code})
	case errors.Is(err, companions.ErrNotFound):
		writeCompanionError(w, http.StatusNotFound, "companion_not_found")
	case errors.Is(err, companions.ErrRevoked):
		writeCompanionError(w, http.StatusConflict, "companion_revoked")
	case errors.Is(err, store.ErrCompanionNameConflict):
		writeCompanionError(w, http.StatusConflict, "name_conflict")
	case errors.Is(err, store.ErrCompanionHandleConflict):
		writeCompanionError(w, http.StatusConflict, "handle_conflict")
	case errors.Is(err, store.ErrCompanionInvalidCursor):
		writeCompanionError(w, http.StatusBadRequest, "invalid_cursor")
	case errors.Is(err, store.ErrCompanionUnauthorized):
		writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, store.ErrCompanionValidation):
		writeCompanionValidation(w, "request", strings.TrimPrefix(err.Error(), store.ErrCompanionValidation.Error()+": "))
	default:
		writeCompanionInternal(w, r, what, err)
	}
}

// companionService returns the route's service, or answers 404 when this
// store keeps no Companion connections.
func (s *Server) companionService(w http.ResponseWriter) (*companions.Service, bool) {
	if s.Companions == nil {
		writeWorkspaceNotFound(w)
		return nil, false
	}
	return s.Companions, true
}

// companionOperator returns the authenticated operator's user ID and the
// route's workspace.
func companionOperator(r *http.Request) (string, string) {
	credential, _ := store.CredentialFromContext(r.Context())
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	return credential.OwnerUserID, workspaceID
}

func writeCompanionSecretJSON(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, body)
}

func companionIssuedBody(issued companions.Issued, token bool) map[string]any {
	body := map[string]any{"companion": issued.Connection}
	if token {
		body["bearer_token"] = issued.BearerToken
	}
	if issued.WebhookSecret != "" {
		body["webhook_secret"] = issued.WebhookSecret
	}
	return body
}

// listCompanions is GET /v1/workspaces/{workspace_id}/companions.
func (s *Server) listCompanions(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	// Connections are configuration entities, like memberships, grants,
	// and environments, so the list takes the shared page parameters with
	// no default page (approved plan v5; component-http-api invariant 19).
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	operator, workspaceID := companionOperator(r)
	connections, err := service.List(r.Context(), operator, workspaceID)
	if err != nil {
		writeCompanionFailure(w, r, "list", err)
		return
	}
	connections, total := companionListPage(page, connections)
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, map[string]any{"companions": connections})
}

// assignableCompanion is one row of the assignment read: the connection's ID
// and name and no other field (component-companions, Public surfaces).
type assignableCompanion struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// listAssignableCompanions is GET
// /v1/workspaces/{workspace_id}/companions/assignable, behind set_assignee.
// It lists each active connection that holds claim_work, in name order, as
// id and name only. It reads the shared page parameters with no default
// page, and the rows are filtered before they are paged, so the total counts
// only assignable connections (component-companions, Public surfaces;
// component-http-api invariant 19).
func (s *Server) listAssignableCompanions(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	_, workspaceID := companionOperator(r)
	connections, err := service.Store.ListCompanionConnections(r.Context(), workspaceID)
	if err != nil {
		writeCompanionFailure(w, r, "list assignable", err)
		return
	}
	rows := make([]assignableCompanion, 0, len(connections))
	for _, connection := range connections {
		if connection.Active() && slices.Contains(connection.Capabilities, core.CapabilityClaimWork) {
			rows = append(rows, assignableCompanion{ID: connection.ID, Name: connection.Name})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].ID < rows[j].ID
	})
	rows, total := companionListPage(page, rows)
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, map[string]any{"companions": rows})
}

// companionListPage returns the page of items that page names and the
// total. Without limit it is the whole list, as the OAuth grant and
// environment lists answer.
func companionListPage[T any](page listPage, items []T) ([]T, int) {
	total := len(items)
	if page.Paged {
		start := min(page.Offset, total)
		end := min(start+page.Limit, total)
		items = items[start:end]
	}
	return items, total
}

// createCompanion is POST /v1/workspaces/{workspace_id}/companions. The
// creating operator owns the connection.
func (s *Server) createCompanion(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	object, err := readCompanionObject(w, r)
	if err == nil {
		err = requireCompanionFields(object, "name", "capabilities", "allowed_stages", "subscribed_event_types", "webhook_url")
	}
	var input companions.CreateInput
	var present bool
	if err == nil {
		input.Name, present, err = companionString(object, "name")
		if err == nil && !present {
			err = &companions.FieldError{Field: "name", Message: "name is required"}
		}
	}
	for _, field := range []struct {
		name   string
		target *[]string
	}{{"capabilities", &input.Capabilities}, {"allowed_stages", &input.AllowedStages}, {"subscribed_event_types", &input.SubscribedEventTypes}} {
		if err != nil {
			break
		}
		var values []string
		values, _, err = companionStrings(object, field.name)
		if values == nil {
			values = []string{}
		}
		*field.target = values
	}
	if err == nil {
		input.WebhookURL, _, err = companionWebhookURL(object)
	}
	if err != nil {
		writeCompanionFailure(w, r, "create", err)
		return
	}
	operator, workspaceID := companionOperator(r)
	issued, err := service.Create(r.Context(), operator, workspaceID, input)
	if err != nil {
		writeCompanionFailure(w, r, "create", err)
		return
	}
	writeCompanionSecretJSON(w, http.StatusCreated, companionIssuedBody(issued, true))
}

// updateCompanion is PATCH
// /v1/workspaces/{workspace_id}/companions/{companionID}.
func (s *Server) updateCompanion(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	object, err := readCompanionObject(w, r)
	if err == nil {
		err = requireCompanionFields(object, "name", "owner_user_id", "capabilities", "allowed_stages", "subscribed_event_types", "webhook_url")
	}
	var input companions.UpdateInput
	if err == nil {
		var value string
		var present bool
		if value, present, err = companionString(object, "name"); err == nil && present {
			input.Name = &value
		}
	}
	if err == nil {
		var value string
		var present bool
		if value, present, err = companionString(object, "owner_user_id"); err == nil && present {
			input.OwnerUserID = &value
		}
	}
	for _, field := range []struct {
		name   string
		target **[]string
	}{{"capabilities", &input.Capabilities}, {"allowed_stages", &input.AllowedStages}, {"subscribed_event_types", &input.SubscribedEventTypes}} {
		if err != nil {
			break
		}
		var values []string
		var present bool
		if values, present, err = companionStrings(object, field.name); err == nil && present {
			*field.target = &values
		}
	}
	if err == nil {
		var value string
		var present bool
		if value, present, err = companionWebhookURL(object); err == nil && present {
			input.WebhookURL = &value
		}
	}
	if err != nil {
		writeCompanionFailure(w, r, "update", err)
		return
	}
	operator, workspaceID := companionOperator(r)
	issued, err := service.Update(r.Context(), operator, workspaceID, chi.URLParam(r, "companionID"), input)
	if err != nil {
		writeCompanionFailure(w, r, "update", err)
		return
	}
	writeCompanionSecretJSON(w, http.StatusOK, companionIssuedBody(issued, false))
}

// readCompanionEmptyBody accepts an empty body or {} for an act without
// fields.
func readCompanionEmptyBody(w http.ResponseWriter, r *http.Request) error {
	object, err := readCompanionObject(w, r)
	if err != nil {
		return err
	}
	return requireCompanionFields(object)
}

// rotateCompanionToken is POST .../{companionID}/rotate-token.
func (s *Server) rotateCompanionToken(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	if err := readCompanionEmptyBody(w, r); err != nil {
		writeCompanionFailure(w, r, "token rotation", err)
		return
	}
	operator, workspaceID := companionOperator(r)
	issued, err := service.RotateToken(r.Context(), operator, workspaceID, chi.URLParam(r, "companionID"))
	if err != nil {
		writeCompanionFailure(w, r, "token rotation", err)
		return
	}
	writeCompanionSecretJSON(w, http.StatusOK, companionIssuedBody(issued, true))
}

// rotateCompanionWebhookSecret is POST
// .../{companionID}/rotate-webhook-secret.
func (s *Server) rotateCompanionWebhookSecret(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	if err := readCompanionEmptyBody(w, r); err != nil {
		writeCompanionFailure(w, r, "webhook secret rotation", err)
		return
	}
	operator, workspaceID := companionOperator(r)
	issued, err := service.RotateWebhookSecret(r.Context(), operator, workspaceID, chi.URLParam(r, "companionID"))
	if err != nil {
		writeCompanionFailure(w, r, "webhook secret rotation", err)
		return
	}
	writeCompanionSecretJSON(w, http.StatusOK, map[string]any{"companion": issued.Connection, "webhook_secret": issued.WebhookSecret})
}

// revokeCompanion is POST .../{companionID}/revoke. A repeat answers the
// same revoked state.
func (s *Server) revokeCompanion(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	if err := readCompanionEmptyBody(w, r); err != nil {
		writeCompanionFailure(w, r, "revocation", err)
		return
	}
	operator, workspaceID := companionOperator(r)
	connection, err := service.Revoke(r.Context(), operator, workspaceID, chi.URLParam(r, "companionID"))
	if err != nil {
		writeCompanionFailure(w, r, "revocation", err)
		return
	}
	writeCompanionSecretJSON(w, http.StatusOK, map[string]any{"companion": connection})
}

// listCompanionAgents is GET /v1/workspaces/{workspace_id}/companions/agents
// for a member with view_workspace or an active companion of the workspace.
func (s *Server) listCompanionAgents(w http.ResponseWriter, r *http.Request) {
	service, ok := s.companionService(w)
	if !ok {
		return
	}
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	agents, err := service.Agents(r.Context(), workspaceID)
	if err != nil {
		writeCompanionFailure(w, r, "agents read", err)
		return
	}
	agents, total := companionListPage(page, agents)
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}
