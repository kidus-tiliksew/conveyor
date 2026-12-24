package httpapi

import (
	"bytes"
	"container/heap"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The public routes of component-reply-links v2 (Public surfaces; invariants
// 1 and 5 to 12, and 17; req-production-feedback AC-9.2 to AC-9.4;
// req-security-boundaries AC-1.6; feature-production-feedback-people v2
// PE-5). POST /v1/reply/form and POST /v1/reply/messages are mounted
// outside the workspace group with no credential middleware. They read no
// Authorization header and no cookie: the link value in the body gives the
// workspace and the crate, and a request through a link binds the system
// actor. The steps that the router applies to every request, the refusal of
// an environment key and of an OAuth bearer outside its own surface
// included, run before these handlers (invariant 9; component-http-api
// invariants 1 and 4).

// replyLinkBodyLimit bounds the body of both public routes
// (component-reply-links, Public surfaces).
const replyLinkBodyLimit = 16 << 10

// The three rate rules and their tables (component-reply-links invariants
// 11 and 12).
const (
	replyLinkSourceBudget = 20
	replyLinkSourceWindow = time.Minute
	replyLinkPairBudget   = 5
	replyLinkPairWindow   = time.Hour
	replyLinkLinkBudget   = 20
	replyLinkLinkWindow   = time.Hour
	replyLinkTableKeys    = 65536
)

// replyLinkRetryAfter is the one Retry-After of every 429 and of a full
// table. It is the same for each rule and for the limit of 50, so the
// answer does not say which of them refused (invariant 11).
const replyLinkRetryAfter = "60"

// The fixed answers of the public routes. None repeats a submitted value.
const (
	replyLinkTooManyMessage = "Too many requests were sent. Try again later."
	replyLinkBusyMessage    = "The server is busy. Try again later."
)

// The shape of a link value: cv_reply_<link id>_<secret>, where the link
// ID is reply_ and 12 bytes in base64url, and the secret is 32 bytes in
// base64url (store.MintReplyLink).
const (
	replyLinkValueIDPrefix = store.ReplyLinkPrefix + "reply_"
	replyLinkValueIDLen    = 16
	replyLinkValueSecret   = 43
	replyLinkValueLen      = len(replyLinkValueIDPrefix) + replyLinkValueIDLen + 1 + replyLinkValueSecret
)

// replyMessageFields are the only members of a message body
// (component-reply-links invariant 8).
var replyMessageFields = []string{"link", "type", "text"}

// replyLinkLimits are the rules of one set of rate tables and the clock that
// judges them. Production uses replyLinkDefaultLimits; a test installs its
// own through replyLinkPublicSets.
type replyLinkLimits struct {
	sourceBudget int
	sourceWindow time.Duration
	pairBudget   int
	pairWindow   time.Duration
	linkBudget   int
	linkWindow   time.Duration
	sourceKeys   int
	pairKeys     int
	linkKeys     int
	now          func() time.Time
}

func replyLinkDefaultLimits(now func() time.Time) replyLinkLimits {
	return replyLinkLimits{
		sourceBudget: replyLinkSourceBudget, sourceWindow: replyLinkSourceWindow,
		pairBudget: replyLinkPairBudget, pairWindow: replyLinkPairWindow,
		linkBudget: replyLinkLinkBudget, linkWindow: replyLinkLinkWindow,
		sourceKeys: replyLinkTableKeys, pairKeys: replyLinkTableKeys, linkKeys: replyLinkTableKeys, now: now,
	}
}

// replyLinkPublicSets holds a set of rate tables that a test installs for
// its server before it builds the router. Production installs none, so the
// router that Handler builds has one set, which both public routes share.
var replyLinkPublicSets sync.Map // *Server -> *replyLinkPublic

// replyLinkPublicRoutes returns the set of rate tables that both public
// routes of one router share.
func (s *Server) replyLinkPublicRoutes() *replyLinkPublic {
	if installed, ok := replyLinkPublicSets.Load(s); ok {
		return installed.(*replyLinkPublic)
	}
	return newReplyLinkPublic(s, replyLinkDefaultLimits(s.feedbackNow))
}

// replyLinkPublic serves the two public routes. Its three tables are kept in
// the server process, so each process counts for itself, and the limit of 50
// is counted in the store (invariant 12).
type replyLinkPublic struct {
	server *Server
	now    func() time.Time
	// mu guards the three tables. No body read and no store call happens
	// under it.
	mu      sync.Mutex
	sources *replyLinkWindows
	pairs   *replyLinkWindows
	links   *replyLinkWindows
}

func newReplyLinkPublic(server *Server, limits replyLinkLimits) *replyLinkPublic {
	return &replyLinkPublic{
		server:  server,
		now:     limits.now,
		sources: newReplyLinkWindows(limits.sourceBudget, limits.sourceWindow, limits.sourceKeys),
		pairs:   newReplyLinkWindows(limits.pairBudget, limits.pairWindow, limits.pairKeys),
		links:   newReplyLinkWindows(limits.linkBudget, limits.linkWindow, limits.linkKeys),
	}
}

// replyLinkJudgement is the answer of a rate rule.
type replyLinkJudgement int

const (
	replyLinkAdmitted replyLinkJudgement = iota
	// replyLinkSpent is a spent budget: 429.
	replyLinkSpent
	// replyLinkFull is a table that can hold no further key: 503.
	replyLinkFull
)

// replyLinkWindows is one fixed-window table of at most maxKeys keys. Each
// key's window starts with its first count. A window that has ended holds no
// place: every judgement first removes the windows that ended, in the order
// of their ends, and a live window is never evicted (invariant 12).
type replyLinkWindows struct {
	budget  int
	window  time.Duration
	maxKeys int
	counts  map[string]*replyLinkWindow
	ends    replyLinkWindowEnds
}

type replyLinkWindow struct {
	key   string
	end   time.Time
	count int
}

// replyLinkWindowEnds is a heap of the live windows, the first to end on
// top. Each key has at most one entry, because a key is removed from the
// table when its entry leaves the heap.
type replyLinkWindowEnds []*replyLinkWindow

func (e replyLinkWindowEnds) Len() int           { return len(e) }
func (e replyLinkWindowEnds) Less(i, j int) bool { return e[i].end.Before(e[j].end) }
func (e replyLinkWindowEnds) Swap(i, j int)      { e[i], e[j] = e[j], e[i] }
func (e *replyLinkWindowEnds) Push(x any)        { *e = append(*e, x.(*replyLinkWindow)) }
func (e *replyLinkWindowEnds) Pop() any {
	old := *e
	last := old[len(old)-1]
	old[len(old)-1] = nil
	*e = old[:len(old)-1]
	return last
}

func newReplyLinkWindows(budget int, window time.Duration, maxKeys int) *replyLinkWindows {
	return &replyLinkWindows{budget: budget, window: window, maxKeys: maxKeys, counts: make(map[string]*replyLinkWindow)}
}

// expire removes every window that has ended at now.
func (t *replyLinkWindows) expire(now time.Time) {
	for len(t.ends) > 0 && !now.Before(t.ends[0].end) {
		ended := heap.Pop(&t.ends).(*replyLinkWindow)
		delete(t.counts, ended.key)
	}
}

// judge answers whether one more count of key fits, and counts nothing.
func (t *replyLinkWindows) judge(key string) replyLinkJudgement {
	if window, ok := t.counts[key]; ok {
		if window.count >= t.budget {
			return replyLinkSpent
		}
		return replyLinkAdmitted
	}
	if len(t.counts) >= t.maxKeys {
		return replyLinkFull
	}
	return replyLinkAdmitted
}

// add counts one for key, and opens its window at now when it has none.
func (t *replyLinkWindows) add(key string, now time.Time) {
	window, ok := t.counts[key]
	if !ok {
		window = &replyLinkWindow{key: key, end: now.Add(t.window)}
		t.counts[key] = window
		heap.Push(&t.ends, window)
	}
	window.count++
}

// countOf returns the count of key's live window, for tests.
func (t *replyLinkWindows) countOf(key string) int {
	if window, ok := t.counts[key]; ok {
		return window.count
	}
	return 0
}

// admitSource judges and counts one request of a source address against the
// rule by source address, which both routes share. A refused request counts
// nothing.
func (p *replyLinkPublic) admitSource(source string) replyLinkJudgement {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.sources.expire(now)
	judgement := p.sources.judge(source)
	if judgement == replyLinkAdmitted {
		p.sources.add(source, now)
	}
	return judgement
}

// admitMessage judges the two rules by link in the order invariant 11 states
// them, the rule for the source through the link first. The first that
// refuses gives the answer, and a message that either refuses counts against
// neither. Both are judged and counted under one lock.
func (p *replyLinkPublic) admitMessage(source, linkID string) replyLinkJudgement {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.pairs.expire(now)
	p.links.expire(now)
	pair := replyLinkPairKey(source, linkID)
	if judgement := p.pairs.judge(pair); judgement != replyLinkAdmitted {
		return judgement
	}
	if judgement := p.links.judge(linkID); judgement != replyLinkAdmitted {
		return judgement
	}
	p.pairs.add(pair, now)
	p.links.add(linkID, now)
	return replyLinkAdmitted
}

// replyLinkPairKey keys the rule for one source address through one link.
// A link ID holds no NUL character, so the key is unambiguous.
func replyLinkPairKey(source, linkID string) string { return source + "\x00" + linkID }

// replyLinkSourceKey is the key of the rule by source address: the address
// that oauthSourceAddress gives, with an IPv6 address cut to its first 64
// bits (invariant 12). An IPv4-mapped address counts as its IPv4 address.
func replyLinkSourceKey(address string) string {
	parsed, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	parsed = parsed.Unmap().WithZone("")
	if parsed.Is6() {
		prefix, err := parsed.Prefix(64)
		if err != nil {
			return address
		}
		return prefix.String()
	}
	return parsed.String()
}

// replyLinkMember is one member of a request body, in the order the body
// holds it. A repeated member appears once for each time.
type replyLinkMember struct {
	name string
	raw  json.RawMessage
}

// parseReplyLinkBody reads a body that is one whole JSON object, member by
// member, so a repeated member and a null one stay visible. It reports false
// for any body that is not one whole JSON object (invariant 9).
func parseReplyLinkBody(body []byte) ([]replyLinkMember, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	var members []replyLinkMember
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		name, ok := token.(string)
		if !ok {
			return nil, false
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, false
		}
		members = append(members, replyLinkMember{name: name, raw: raw})
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, false
	}
	return members, true
}

// replyLinkValue returns the body's link value when the body holds exactly
// one link member, it is a string, and the string has the shape of an issued
// value. Any other link member is a link that is not active (invariant 9).
// The ID inside the value is never used: the stored record found by the
// value's digest names the link.
func replyLinkValue(members []replyLinkMember) (string, bool) {
	var raw json.RawMessage
	found := 0
	for _, member := range members {
		if member.name == "link" {
			found++
			raw = member.raw
		}
	}
	if found != 1 || !utf8.Valid(raw) || environmentNull(raw) {
		return "", false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || !replyLinkValueWellFormed(value) {
		return "", false
	}
	return value, true
}

// replyLinkValueWellFormed reports whether value has the shape that
// store.MintReplyLink issues, in canonical base64url.
func replyLinkValueWellFormed(value string) bool {
	if len(value) != replyLinkValueLen || !strings.HasPrefix(value, replyLinkValueIDPrefix) {
		return false
	}
	rest := value[len(replyLinkValueIDPrefix):]
	id, secret := rest[:replyLinkValueIDLen], rest[replyLinkValueIDLen+1:]
	if rest[replyLinkValueIDLen] != '_' {
		return false
	}
	strict := base64.RawURLEncoding.Strict()
	if decoded, err := strict.DecodeString(id); err != nil || len(decoded) != 12 {
		return false
	}
	decoded, err := strict.DecodeString(secret)
	return err == nil && len(decoded) == 32
}

// replyLinkAdmission is a request that passed the first three checks: the
// rule by source address, the size of the body, and the link. arrived is the
// time the request arrived, read before the body and before any store call,
// so a slow body or lookup does not move it (component-feedback-reports v9
// invariant 35).
type replyLinkAdmission struct {
	arrived time.Time
	source  string
	members []replyLinkMember
	link    store.ReplyLinkRecord
}

// admit makes the first three checks of invariant 9 in order and answers
// the request when one fails. The rule by source address is judged before
// the body is read. The link is found by the digest of its value, which the
// store compares in constant time, and an unknown value and a revoked link
// make the same one read (invariants 3 and 10).
func (p *replyLinkPublic) admit(w http.ResponseWriter, r *http.Request) (replyLinkAdmission, bool) {
	arrived := p.now()
	source := replyLinkSourceKey(p.server.oauthSourceAddress(r))
	if !writeReplyLinkJudgement(w, p.admitSource(source)) {
		return replyLinkAdmission{}, false
	}
	body, err := readBoundedBody(w, r, replyLinkBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return replyLinkAdmission{}, false
	}
	var members []replyLinkMember
	parsed := false
	if err == nil {
		members, parsed = parseReplyLinkBody(body)
	}
	value, wellFormed := replyLinkValue(members)
	if !parsed || !wellFormed {
		// A body that could not be read whole holds no well-formed value.
		writeReplyLinkNotActive(w, r)
		return replyLinkAdmission{}, false
	}
	links, ok := p.server.Store.(store.ReplyLinkStore)
	if !ok {
		http.Error(w, "reply links are not available on this store", http.StatusNotImplemented)
		return replyLinkAdmission{}, false
	}
	record, err := links.ReplyLinkByDigest(r.Context(), store.ReplyLinkDigest(value))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeReplyLinkNotActive(w, r)
		return replyLinkAdmission{}, false
	case err != nil:
		// No link is known yet, so the failure line names none.
		writeReplyLinkStoreFailure(w, r, err, store.ReplyLinkRecord{})
		return replyLinkAdmission{}, false
	case !record.Active():
		writeReplyLinkNotActive(w, r)
		return replyLinkAdmission{}, false
	}
	return replyLinkAdmission{arrived: arrived, source: source, members: members, link: record}, true
}

// scope binds the link's workspace and the system actor. A reply link
// belongs to no person, so nothing the request carries becomes its actor
// (feature-production-feedback-people v2, Change; DEC-148).
func (a replyLinkAdmission) scope(r *http.Request) *http.Request {
	ctx := store.WithWorkspace(store.WithActor(r.Context(), store.SystemActor()), a.link.Workspace)
	return r.WithContext(ctx)
}

// form serves POST /v1/reply/form. It makes the first three checks and
// answers 200 with the crate's current name and nothing else, under
// Cache-Control: no-store. It judges no member but link (invariants 7 and
// 9). It reads the name alone through CrateNames. A crate that the read
// does not return is CrateNotFoundError and takes the store failure path.
func (p *replyLinkPublic) form(w http.ResponseWriter, r *http.Request) {
	admission, ok := p.admit(w, r)
	if !ok {
		return
	}
	crates, ok := p.server.Store.(store.CrateStore)
	if !ok {
		http.Error(w, "crates are not available on this store", http.StatusNotImplemented)
		return
	}
	r = admission.scope(r)
	crateID := admission.link.CrateID
	names, err := crates.CrateNames(r.Context(), []string{crateID})
	if err != nil {
		writeReplyLinkStoreFailure(w, r, err, admission.link)
		return
	}
	name, found := names[crateID]
	if !found {
		writeReplyLinkStoreFailure(w, r, &store.CrateNotFoundError{ID: crateID}, admission.link)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"crate_name": name})
}

// message serves POST /v1/reply/messages. After the first three checks it
// checks the other fields, judges the two rules by link, and calls the
// store's write, which checks the link again and applies the limit of 50 in
// its own transaction. It answers 202 with an empty object (invariants 5, 8,
// 9, and 11).
func (p *replyLinkPublic) message(w http.ResponseWriter, r *http.Request) {
	admission, ok := p.admit(w, r)
	if !ok {
		return
	}
	writer, ok := p.server.Store.(store.ReplyMessageStore)
	if !ok {
		http.Error(w, "reply messages are not available on this store", http.StatusNotImplemented)
		return
	}
	messageType, text, refusal := decodeReplyMessage(admission.members)
	if refusal != nil {
		writeReplyMessageRefusal(w, refusal)
		return
	}
	if !writeReplyLinkJudgement(w, p.admitMessage(admission.source, admission.link.ID)) {
		return
	}
	r = admission.scope(r)
	report, err := writer.RecordReplyMessage(r.Context(), store.ReplyMessage{LinkID: admission.link.ID, Type: messageType, Text: text, ArrivedAt: admission.arrived})
	var field *store.FeedbackFieldError
	switch {
	case err == nil:
		logReplyLink(r.Context(), admission.link.CrateID, admission.link.ID, "message_stored")
		workspace, scoped := store.WorkspaceFromContext(r.Context())
		notify := scoped && p.server.Notifier.Enabled() && report.ID != ""
		var run store.WorkspaceRun
		if notify {
			run, notify = p.server.acceptBackgroundWork(workspace)
		}
		writeJSON(w, http.StatusAccepted, struct{}{})
		// The stored message enters the Inbox and notifies the feedback
		// category by its report ID off the request on bounded slots. A link
		// is no person. The event names the message with the stored report's
		// redacted summary, never with the text as it arrived, and never
		// carries the link secret (component-operator-notifications v6
		// invariants 13, 14, and 20; component-feedback-reports invariant 35).
		// The hook reads the crate's name once, and with mail disabled no job
		// starts and nothing is read (invariant 11).
		if notify {
			crates, _ := p.server.Store.(store.CrateStore)
			p.server.dispatchReplyMessageNotification(run, crates, workspace, report, admission.link.CrateID)
		}
	case errors.Is(err, store.ErrReplyLinkRevoked), errors.Is(err, store.ErrNotFound):
		// The link was revoked after the first check (invariants 5 and 10).
		logReplyLink(r.Context(), admission.link.CrateID, admission.link.ID, "message_refused_link_not_active")
		writeReplyLinkNotActive(w, r)
	case errors.Is(err, store.ErrReplyMessageLimit):
		logReplyLink(r.Context(), admission.link.CrateID, admission.link.ID, "message_refused_inbox_limit")
		writeReplyLinkTooMany(w)
	case errors.As(err, &field):
		writeReplyMessageRefusal(w, field)
	default:
		writeReplyLinkStoreFailure(w, r, err, admission.link)
	}
}

// decodeReplyMessage checks the members of a message body after its link
// was admitted: no member but link, type, and text; type once, and problem
// or request; text once, a string of valid UTF-8 with no NUL character, and
// 1 to 2,000 characters after the white space at its ends is removed
// (invariant 8). It returns the trimmed text. A refusal names a fixed field
// and a fixed message and never a submitted value.
func decodeReplyMessage(members []replyLinkMember) (messageType, text string, refusal *store.FeedbackFieldError) {
	counts := map[string]int{}
	raws := map[string]json.RawMessage{}
	for _, member := range members {
		known := false
		for _, name := range replyMessageFields {
			if member.name == name {
				known = true
			}
		}
		if !known {
			return "", "", replyMessageRefusal("body", "must hold only link, type, and text")
		}
		counts[member.name]++
		raws[member.name] = member.raw
	}
	for _, name := range []string{"type", "text"} {
		switch counts[name] {
		case 0:
			return "", "", replyMessageRefusal(name, "is required")
		case 1:
		default:
			return "", "", replyMessageRefusal(name, "must appear once")
		}
	}
	raw := raws["type"]
	if environmentNull(raw) || json.Unmarshal(raw, &messageType) != nil || (messageType != store.ReplyMessageProblem && messageType != store.ReplyMessageRequest) {
		return "", "", replyMessageRefusal("type", "must be problem or request")
	}
	raw = raws["text"]
	if environmentNull(raw) || json.Unmarshal(raw, &text) != nil {
		return "", "", replyMessageRefusal("text", "must be a string")
	}
	// encoding/json puts a replacement character in place of invalid UTF-8
	// and of half a surrogate pair, so the raw member is checked.
	if !utf8.Valid(raw) || feedbackUnpairedSurrogate(raw) {
		return "", "", replyMessageRefusal("text", "must be valid UTF-8 text")
	}
	if strings.ContainsRune(text, 0) {
		return "", "", replyMessageRefusal("text", "must not hold a NUL character")
	}
	text = strings.TrimSpace(text)
	if count := utf8.RuneCountInString(text); count < 1 || count > store.ReplyMessageSummaryMax {
		return "", "", replyMessageRefusal("text", "must be 1 to "+strconv.Itoa(store.ReplyMessageSummaryMax)+" characters after the white space at its ends is removed")
	}
	return messageType, text, nil
}

func replyMessageRefusal(field, message string) *store.FeedbackFieldError {
	return &store.FeedbackFieldError{Field: field, Message: message}
}

// writeReplyMessageRefusal answers 400 invalid_message with the field and a
// message that repeats no submitted value.
func writeReplyMessageRefusal(w http.ResponseWriter, refusal *store.FeedbackFieldError) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_message", "field": refusal.Field, "message": refusal.Message})
}

// writeReplyLinkJudgement answers a refused rate rule and reports whether
// the rule admitted the request.
func writeReplyLinkJudgement(w http.ResponseWriter, judgement replyLinkJudgement) bool {
	switch judgement {
	case replyLinkSpent:
		writeReplyLinkTooMany(w)
		return false
	case replyLinkFull:
		w.Header().Set("Retry-After", replyLinkRetryAfter)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "busy", "message": replyLinkBusyMessage})
		return false
	}
	return true
}

// writeReplyLinkTooMany is the one 429 of the three rate rules and of the
// limit of 50. It does not say which of them refused (invariant 11).
func writeReplyLinkTooMany(w http.ResponseWriter) {
	w.Header().Set("Retry-After", replyLinkRetryAfter)
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests", "message": replyLinkTooManyMessage})
}

// writeReplyLinkNotActive answers a link that is not active as the router
// answers a POST to an unclaimed /v1 path (invariant 10).
func writeReplyLinkNotActive(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

// writeReplyLinkStoreFailure answers 503 retryable with Retry-After when
// the store asks the caller to send again, and otherwise the generic 500 of
// DEC-105. The failure line holds the request ID, the route, the workspace,
// the crate's ID, the link's ID when the link is known, an outcome, and a
// fixed class of the failure. It never holds the backend's error text, which
// can repeat the submitted message (component-reply-links v2 invariant 17;
// component-feedback-reports v9 invariant 29).
func writeReplyLinkStoreFailure(w http.ResponseWriter, r *http.Request, err error, link store.ReplyLinkRecord) {
	if errors.Is(err, store.ErrRetryable) {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "retryable", "message": storeRetryableMessage})
		return
	}
	log.Printf("httpapi: reply link: workspace=%q crate=%q link=%q outcome=store_failure request_id=%q method=%s path=%q failure=%s",
		link.Workspace, link.CrateID, link.ID, middleware.GetReqID(r.Context()), r.Method, r.URL.Path, replyLinkFailureClass(err))
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// replyLinkFailureClass names a store failure by a fixed class and never by
// its text.
func replyLinkFailureClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "store_error"
	}
}
