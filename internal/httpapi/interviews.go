package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// interviewBodyLimit leaves room for whitespace and escapes around a state of
// the largest size.
const interviewBodyLimit = 2 * core.InterviewStateMaxBytes

const (
	interviewConflictMessage = "Another client saved this interview first, and this save changed nothing. Read the interview again, apply your change to that state, and save with its revision."
	interviewNotFoundMessage = "The interview was not found."
	interviewBuiltMessage    = "This interview was already built, so it cannot change or be built again. This request changed nothing. Read its build to see what it created."
)

var (
	errInterviewNotFound     = fmt.Errorf("interview_not_found: %w", store.ErrNotFound)
	errInterviewsUnavailable = errors.New("interviews are not available on this store")
)

// interviewArgumentError is a request that the caller corrects.
type interviewArgumentError string

func (e interviewArgumentError) Error() string { return string(e) }

// interviewView adds the undecided topics and the agent's instructions, which
// Conveyor derives from the draft and no client can write.
type interviewView struct {
	core.Interview
	UndecidedTopics []core.InterviewUndecidedTopic `json:"undecided_topics"`
	InterviewPrompt string                         `json:"interview_prompt"`
}

type interviewPageView struct {
	store.InterviewPage
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

// carriesCompanionToken reports whether any Authorization value of the request
// holds a Companion token, in any case of the scheme.
func carriesCompanionToken(r *http.Request) bool {
	return slices.ContainsFunc(r.Header.Values("Authorization"), func(value string) bool {
		_, token, _ := strings.Cut(strings.TrimSpace(value), " ")
		return companions.IsToken(strings.TrimSpace(token))
	})
}

// requirePerson admits only a person who is a live member with every named
// capability. The credential check refuses a request that carries a Companion
// token, also beside a person's session. The act that builds a project from an
// interview mounts behind this guard.
func (s *Server) requirePerson(capabilities ...core.Capability) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		for _, capability := range slices.Backward(capabilities) {
			next = s.requireWorkspaceCapability(capability)(next)
		}
		return s.requireWorkspaceAuth(s.resolveWorkspaceContext(s.requireWorkspaceCapability(core.CapabilityViewWorkspace)(next)))
	}
}

// requireInterviewAccess admits a person who can propose documents, or a
// Companion connection of the path's workspace that holds run_interviews. A
// draft is private to them, so a read needs the same permission as a save.
func (s *Server) requireInterviewAccess(next http.Handler) http.Handler {
	person := s.requirePerson(core.CapabilityProposeDocuments)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := companionBearer(r)
		if !ok {
			person.ServeHTTP(w, r)
			return
		}
		authenticated, ok := s.authenticateCompanion(w, r, token)
		if !ok {
			return
		}
		connection, _ := companionFromContext(authenticated.Context())
		if !slices.Contains(connection.Capabilities, core.CapabilityRunInterviews) {
			writeInterviewRefusal(w, http.StatusForbidden, "forbidden", "This Companion connection cannot run interviews.")
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

func (s *Server) mountInterviewRoutes(r chi.Router) {
	const base = "/workspaces/{workspace_id}/interviews"
	r.With(s.requireInterviewAccess).Post(base, s.createInterview)
	r.With(s.requireInterviewAccess).Get(base, s.listInterviews)
	r.With(s.requireInterviewAccess).Get(base+"/{id}", s.getInterview)
	r.With(s.requireInterviewAccess).Put(base+"/{id}", s.putInterview)
	r.With(s.requireInterviewAccess).Get(base+"/{id}/documents", s.listInterviewDocuments)
	r.With(s.requireInterviewAccess).Get(base+"/{id}/decisions", s.listInterviewDecisions)
	// Build confirms documents, can set a mode and files tasks, so permission to
	// draft an interview is not enough for it, and no Companion reaches it.
	r.With(s.requirePerson(store.InterviewBuildCapabilities...)).Get(base+"/{id}/build", s.getInterviewBuild)
	r.With(s.requirePerson(store.InterviewBuildCapabilities...)).Post(base+"/{id}/build", s.postInterviewBuild)
}

func writeInterviewRefusal(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func writeInterviewError(w http.ResponseWriter, r *http.Request, err error) {
	var argument interviewArgumentError
	switch {
	case errors.As(err, &argument):
		writeInterviewRefusal(w, http.StatusBadRequest, "invalid_request", argument.Error())
	case errors.Is(err, core.ErrInterviewInvalid):
		writeInterviewRefusal(w, http.StatusBadRequest, "invalid_interview", err.Error())
	case errors.Is(err, store.ErrInterviewConflict):
		writeInterviewRefusal(w, http.StatusConflict, "interview_conflict", interviewConflictMessage)
	case errors.Is(err, store.ErrInterviewBuilt):
		writeInterviewRefusal(w, http.StatusConflict, "interview_built", interviewBuiltMessage)
	case errors.Is(err, errInterviewNotFound):
		writeInterviewRefusal(w, http.StatusNotFound, "interview_not_found", interviewNotFoundMessage)
	case errors.Is(err, store.ErrNotFound):
		writeInterviewRefusal(w, http.StatusNotFound, "not_found", "No active document or decision has this ID.")
	case errors.Is(err, errInterviewsUnavailable):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	default:
		writeStoreFailure(w, r, err)
	}
}

// The four functions below serve both transports, so a dashboard and an agent
// get the same checks and the same record.

func (s *Server) interviewStore() (store.InterviewStore, error) {
	backend, ok := s.Store.(store.InterviewStore)
	if !ok {
		return nil, errInterviewsUnavailable
	}
	return backend, nil
}

func viewInterview(interview core.Interview, err error) (interviewView, error) {
	if errors.Is(err, store.ErrNotFound) {
		return interviewView{}, errInterviewNotFound
	}
	if err != nil {
		return interviewView{}, err
	}
	return interviewView{Interview: interview, UndecidedTopics: interview.State.UndecidedTopics(), InterviewPrompt: interviewPrompt(interview.State)}, nil
}

func (s *Server) startInterview(ctx context.Context, rawState []byte) (interviewView, error) {
	backend, err := s.interviewStore()
	if err != nil {
		return interviewView{}, err
	}
	state, err := s.parseInterviewRequestState(ctx, rawState)
	if err != nil {
		return interviewView{}, err
	}
	interview, err := backend.CreateInterview(ctx, state)
	return viewInterview(interview, err)
}

func (s *Server) pageInterviews(ctx context.Context, limit, offset int) (interviewPageView, error) {
	backend, err := s.interviewStore()
	if err != nil {
		return interviewPageView{}, err
	}
	page, err := backend.ListInterviews(ctx, store.InterviewListQuery{Limit: limit, Offset: offset})
	return interviewPageView{InterviewPage: page, Limit: limit, Offset: offset}, err
}

func (s *Server) readInterview(ctx context.Context, id string) (interviewView, error) {
	backend, err := s.interviewStore()
	if err != nil {
		return interviewView{}, err
	}
	return viewInterview(backend.GetInterview(ctx, id))
}

func (s *Server) saveInterview(ctx context.Context, id string, revision int64, rawState []byte) (interviewView, error) {
	backend, err := s.interviewStore()
	if err != nil {
		return interviewView{}, err
	}
	state, err := s.parseInterviewRequestState(ctx, rawState)
	if err != nil {
		return interviewView{}, err
	}
	return viewInterview(backend.SaveInterview(ctx, id, revision, state))
}

func (s *Server) parseInterviewRequestState(ctx context.Context, raw []byte) (core.InterviewState, error) {
	// The JSON decoder would replace half of a surrogate pair, and the saved
	// text would then differ from the text that was sent.
	if !pairedEscapes(raw) {
		return core.InterviewState{}, fmt.Errorf("%w: state holds an incomplete escape", core.ErrInterviewInvalid)
	}
	state, err := core.ParseInterviewState(raw)
	if err != nil {
		return core.InterviewState{}, err
	}
	// Known credentials and secret-like values are never stored. All other text
	// stays exactly as it was sent.
	redactor, err := s.mcpReadRedactor(ctx)
	if err != nil {
		return core.InterviewState{}, err
	}
	// A replaced ID would break the links to it, so an ID that looks like a
	// credential is refused.
	for _, id := range state.LocalIDs() {
		if clean, _ := redactor.Redact(id); clean != id {
			return core.InterviewState{}, fmt.Errorf("%w: an ID in the state looks like a credential", core.ErrInterviewInvalid)
		}
	}
	return state.MapText(func(text string) string {
		clean, _ := redactor.Redact(text)
		return clean
	}), nil
}

// interviewBody reads one JSON object that holds exactly the named fields.
func interviewBody(w http.ResponseWriter, r *http.Request, names ...string) (map[string]json.RawMessage, bool) {
	raw, err := readBoundedBody(w, r, interviewBodyLimit)
	if err != nil {
		writeBodyDecodeError(w, err)
		return nil, false
	}
	fields, duplicate, err := strictEnvironmentObject(raw)
	if err != nil {
		writeInterviewRefusal(w, http.StatusBadRequest, "invalid_request", "The body must be one JSON object.")
		return nil, false
	}
	complete := duplicate == "" && len(fields) == len(names)
	for _, name := range names {
		_, present := fields[name]
		complete = complete && present
	}
	if !complete {
		writeInterviewRefusal(w, http.StatusBadRequest, "invalid_request", "The body must hold exactly these fields, once each: "+strings.Join(names, ", ")+".")
		return nil, false
	}
	return fields, true
}

func (s *Server) createInterview(w http.ResponseWriter, r *http.Request) {
	fields, ok := interviewBody(w, r, "state")
	if !ok {
		return
	}
	view, err := s.startInterview(r.Context(), fields["state"])
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) listInterviews(w http.ResponseWriter, r *http.Request) {
	limit, offset, err := interviewPageQuery(r)
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	page, err := s.pageInterviews(r.Context(), limit, offset)
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) getInterview(w http.ResponseWriter, r *http.Request) {
	view, err := s.readInterview(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) putInterview(w http.ResponseWriter, r *http.Request) {
	fields, ok := interviewBody(w, r, "expected_revision", "state")
	if !ok {
		return
	}
	revision, err := exactWholeNumber("expected_revision", fields["expected_revision"], 1, math.MaxInt64)
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	view, err := s.saveInterview(r.Context(), chi.URLParam(r, "id"), revision, fields["state"])
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// exactWholeNumber reads the literal that the client sent. It goes through no
// float, which would round a fraction to a whole number.
func exactWholeNumber(field string, raw []byte, low, high int64) (int64, error) {
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || value < low || value > high {
		return 0, interviewArgumentError(fmt.Sprintf("%s must be a whole number from %d to %d", field, low, high))
	}
	return value, nil
}

func interviewPageQuery(r *http.Request) (limit, offset int, err error) {
	limit = store.InterviewListDefaultLimit
	for name, bound := range map[string]struct {
		target   *int
		min, max int
	}{"limit": {&limit, 1, store.InterviewListMaxLimit}, "offset": {&offset, 0, store.InterviewListMaxOffset}} {
		text := r.URL.Query().Get(name)
		if text == "" {
			continue
		}
		value, parseErr := strconv.Atoi(text)
		if parseErr != nil || value < bound.min || value > bound.max {
			return 0, 0, interviewArgumentError(fmt.Sprintf("%s must be a whole number from %d to %d", name, bound.min, bound.max))
		}
		*bound.target = value
	}
	return limit, offset, nil
}

// admitInterviewRead is the check of every document or decision read that names
// an interview. It runs before the read looks anything up. The interview must be
// in the caller's workspace, and only active requirements, designs and decisions
// are in scope. Anything else reads as missing or is refused.
func (s *Server) admitInterviewRead(ctx context.Context, name string, args map[string]any) error {
	if _, err := s.readInterview(ctx, readString(args, "interview_id")); err != nil {
		return err
	}
	for _, field := range []string{"work_order_id", "session_id", "local_id"} {
		if _, supplied := args[field]; supplied {
			return interviewArgumentError(field + " cannot be combined with interview_id")
		}
	}
	return s.admitActiveCorpusRead(ctx, name, args, activeCorpusInterview)
}

// activeCorpusRoute names a read route that covers only active authority, for
// the refusals that the route's caller corrects.
type activeCorpusRoute struct {
	subject string
	search  string
}

var (
	activeCorpusInterview = activeCorpusRoute{subject: "an interview", search: "interview_id in a search"}
	activeCorpusClaim     = activeCorpusRoute{subject: "a Companion claim read", search: "a Companion claim search"}
	// activeCorpusWorkOrderToken is the read route of a work-order token.
	activeCorpusWorkOrderToken = activeCorpusRoute{subject: "a work-order token read", search: "a work-order token search"}
)

// admitActiveCorpusRead holds a read to active requirements, designs and
// decisions before the read looks anything up: no archive or history opt-in,
// no informative reference, no search of another version, and, for one
// document, only its current confirmed version. Anything else reads as
// missing or is refused. The interview and the Companion claim routes share
// it, so both read the same active authority.
func (s *Server) admitActiveCorpusRead(ctx context.Context, name string, args map[string]any, route activeCorpusRoute) error {
	if readBool(args, "include_archived") || readBool(args, "include_history") || readString(args, "kind") == "reference" {
		return interviewArgumentError(route.subject + " reads only active requirements, designs and decisions")
	}
	_, versioned := args["version"]
	if name == "search_documents" && versioned {
		return interviewArgumentError("version cannot be combined with " + route.search)
	}
	if name != "get_document" {
		return nil
	}
	identity, err := s.mcpDocumentIdentity(ctx, map[string]any{"kind": args["kind"], "document_id": args["document_id"], "include_archived": true})
	if err != nil {
		return err
	}
	if identity["active_authority"] != true {
		return store.ErrNotFound
	}
	// A later page of a section names the version that the first page returned.
	if version, _ := selectDocumentVersion(args, identity); version != identity["current_version"].(int) {
		return store.ErrNotFound
	}
	return nil
}

// activeCorpusScopeKey marks a read context that admitActiveCorpusRead
// admitted for a Companion claim.
type activeCorpusScopeKey struct{}

func withActiveCorpusScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, activeCorpusScopeKey{}, true)
}

// activeCorpusScope reports whether a read covers only active authority: it
// names an interview, or a Companion claim admitted it.
func activeCorpusScope(ctx context.Context, args map[string]any) bool {
	marked, _ := ctx.Value(activeCorpusScopeKey{}).(bool)
	return marked || readString(args, "interview_id") != ""
}

// interviewReadArgs copies the allowed query fields of a request.
func interviewReadArgs(r *http.Request, names ...string) (map[string]any, error) {
	args := map[string]any{"interview_id": chi.URLParam(r, "id")}
	for name, values := range r.URL.Query() {
		if name == "limit" || name == "offset" || name == "workspace_id" {
			continue
		}
		if !slices.Contains(names, name) {
			return nil, interviewArgumentError("the request holds an unknown query field")
		}
		if len(values) != 1 || strings.TrimSpace(values[0]) == "" || len(values[0]) > 256 {
			return nil, interviewArgumentError(name + " must hold 1 to 256 bytes, once")
		}
		args[name] = values[0]
	}
	if kind, supplied := args["kind"]; supplied && kind != "requirement" && kind != "system_design" {
		return nil, interviewArgumentError("kind must be requirement or system_design")
	}
	return args, nil
}

// listInterviewDocuments lists the active documents, reads one by ID, or
// searches their text, with the readers that serve agents.
func (s *Server) listInterviewDocuments(w http.ResponseWriter, r *http.Request) {
	args, err := interviewReadArgs(r, "kind", "document_id", "query")
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	_, one := args["document_id"]
	_, search := args["query"]
	switch {
	case one && search:
		err = interviewArgumentError("document_id and query cannot be combined")
	case one && args["kind"] == nil:
		err = interviewArgumentError("document_id needs kind")
	case one:
		s.writeInterviewItems(w, r, args, "get_document")
		return
	case search:
		s.writeInterviewSearch(w, r, args)
		return
	case args["kind"] != nil:
		s.writeInterviewItems(w, r, args, "list_documents")
		return
	default:
		s.writeInterviewItems(w, r, args, "list_documents", "requirement", "system_design")
		return
	}
	writeInterviewError(w, r, err)
}

func (s *Server) listInterviewDecisions(w http.ResponseWriter, r *http.Request) {
	args, err := interviewReadArgs(r, "decision_id", "query")
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	if args["decision_id"] == nil {
		s.writeInterviewItems(w, r, args, "list_decisions")
		return
	}
	if args["query"] != nil {
		writeInterviewError(w, r, interviewArgumentError("decision_id and query cannot be combined"))
		return
	}
	s.writeInterviewItems(w, r, args, "get_decision")
}

func (s *Server) writeInterviewSearch(w http.ResponseWriter, r *http.Request, args map[string]any) {
	limit, offset, err := interviewPageQuery(r)
	if err == nil && offset != 0 {
		err = interviewArgumentError("a search has no offset")
	}
	if err == nil {
		err = s.admitInterviewRead(r.Context(), "search_documents", args)
	}
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	page, err := s.mcpDocumentSearch(r.Context(), args, limit)
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// writeInterviewItems runs one agent reader, once for each kind when kinds are
// named, and answers one redacted page.
func (s *Server) writeInterviewItems(w http.ResponseWriter, r *http.Request, args map[string]any, name string, kinds ...string) {
	limit, offset, err := interviewPageQuery(r)
	if err == nil {
		err = s.admitInterviewRead(r.Context(), name, args)
	}
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	var items []any
	if len(kinds) == 0 {
		items, err = s.mcpReadItems(r.Context(), name, args)
	}
	for _, kind := range kinds {
		args["kind"] = kind
		var more []any
		if more, err = s.mcpReadItems(r.Context(), name, args); err != nil {
			break
		}
		items = append(items, more...)
	}
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	redactor, err := s.mcpReadRedactor(r.Context())
	if err != nil {
		writeInterviewError(w, r, err)
		return
	}
	start := min(offset, len(items))
	page := struct {
		Items  []json.RawMessage `json:"items"`
		Total  int               `json:"total"`
		Limit  int               `json:"limit"`
		Offset int               `json:"offset"`
	}{Items: []json.RawMessage{}, Total: len(items), Limit: limit, Offset: offset}
	for _, item := range items[start:min(start+limit, len(items))] {
		data, err := renderMCPReadItem(item, redactor)
		if err != nil {
			writeInterviewError(w, r, err)
			return
		}
		page.Items = append(page.Items, data)
	}
	writeJSON(w, http.StatusOK, page)
}
