package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// The public reply-link routes of component-reply-links v2 (Public
// surfaces; invariants 1, 5 to 12, and 17; req-production-feedback AC-9.2
// to AC-9.4; req-security-boundaries AC-1.6; feature-production-feedback-people
// v2 PE-5). The harness is a real router over the volatile backend, behind a
// store double that records the reply-link reads, can fail or interleave a
// store call, and can report request metrics, so the measured store path
// answers with a Server-Timing header as a production backend does.

// replyLinkStoreDouble wraps the volatile backend. It records each reply-link
// and crate read that the public routes make.
type replyLinkStoreDouble struct {
	store.Backend
	links      store.ReplyLinkStore
	messages   store.ReplyMessageStore
	capability dbmetrics.Capability

	mu           sync.Mutex
	calls        []string
	digestErr    error
	afterDigest  func()
	crateErr     error
	crateMissing bool
	crateIDs     [][]string
	recordErr    error
	beforeRecord func()
	received     []store.ReplyMessage
}

func (d *replyLinkStoreDouble) RequestMetrics() dbmetrics.Capability { return d.capability }

func (d *replyLinkStoreDouble) record(call string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, call)
}

// takeCalls returns the recorded calls and forgets them.
func (d *replyLinkStoreDouble) takeCalls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	calls := d.calls
	d.calls = nil
	return calls
}

func (d *replyLinkStoreDouble) CreateReplyLink(ctx context.Context, crateID string) (store.IssuedReplyLink, error) {
	return d.links.CreateReplyLink(ctx, crateID)
}

func (d *replyLinkStoreDouble) RevokeReplyLink(ctx context.Context, crateID string) (string, error) {
	return d.links.RevokeReplyLink(ctx, crateID)
}

func (d *replyLinkStoreDouble) ActiveReplyLink(ctx context.Context, crateID string) (*store.ReplyLink, error) {
	return d.links.ActiveReplyLink(ctx, crateID)
}

func (d *replyLinkStoreDouble) ReplyLinkByDigest(ctx context.Context, digest []byte) (store.ReplyLinkRecord, error) {
	d.record("ReplyLinkByDigest")
	if d.afterDigest != nil {
		d.afterDigest()
	}
	if d.digestErr != nil {
		return store.ReplyLinkRecord{}, d.digestErr
	}
	return d.links.ReplyLinkByDigest(ctx, digest)
}

// GetCrate records a full crate read, which no public route makes.
func (d *replyLinkStoreDouble) GetCrate(ctx context.Context, id string) (store.CrateRecord, error) {
	d.record("GetCrate")
	return d.Backend.GetCrate(ctx, id)
}

// CrateNames records the form's name read and the crate IDs it names. With
// crateMissing set it returns no entry and no error for this route only, so
// the crate and its link stay as they are.
func (d *replyLinkStoreDouble) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	d.record("CrateNames")
	d.mu.Lock()
	d.crateIDs = append(d.crateIDs, slices.Clone(ids))
	d.mu.Unlock()
	if d.crateErr != nil {
		return nil, d.crateErr
	}
	if d.crateMissing {
		return map[string]string{}, nil
	}
	return d.Backend.CrateNames(ctx, ids)
}

// takeCrateIDs returns the crate IDs of each recorded name read and forgets
// them.
func (d *replyLinkStoreDouble) takeCrateIDs() [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	ids := d.crateIDs
	d.crateIDs = nil
	return ids
}

func (d *replyLinkStoreDouble) RecordReplyMessage(ctx context.Context, message store.ReplyMessage) (store.FeedbackReport, error) {
	d.record("RecordReplyMessage")
	d.mu.Lock()
	d.received = append(d.received, message)
	d.mu.Unlock()
	if d.beforeRecord != nil {
		d.beforeRecord()
	}
	if d.recordErr != nil {
		return store.FeedbackReport{}, d.recordErr
	}
	return d.messages.RecordReplyMessage(ctx, message)
}

// replyLinkTestClock is the clock of the rate tables and of the arrival.
type replyLinkTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *replyLinkTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *replyLinkTestClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type replyPublicHarness struct {
	*environmentHarness
	double *replyLinkStoreDouble
	set    *replyLinkPublic
	clock  *replyLinkTestClock
	crate  store.Crate
	link   replyLinkCreatedResponse
}

// newReplyPublicHarness builds a server over the store double with the
// production limits, which edit may change, installs its rate tables, and
// creates the crate "Replies" with an active link.
func newReplyPublicHarness(t *testing.T, capability dbmetrics.Capability, edit func(*replyLinkLimits)) *replyPublicHarness {
	t.Helper()
	h := newEnvironmentHarness(t)
	double := &replyLinkStoreDouble{Backend: h.st, links: h.st.(store.ReplyLinkStore), messages: h.st.(store.ReplyMessageStore), capability: capability}
	server := NewServer(double)
	server.Workspaces, server.ConfigStore = h.st, h.st
	server.InvitationDelivery.PublicURL = oauthTestIssuer
	server.TrustedProxies = nil
	clock := &replyLinkTestClock{now: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	limits := replyLinkDefaultLimits(clock.Now)
	if edit != nil {
		edit(&limits)
	}
	set := newReplyLinkPublic(server, limits)
	replyLinkPublicSets.Store(server, set)
	t.Cleanup(func() { replyLinkPublicSets.Delete(server) })
	h.server = server
	h.handler = server.Handler()
	p := &replyPublicHarness{environmentHarness: h, double: double, set: set, clock: clock}
	p.crate, p.link = p.newLink("Replies")
	double.takeCalls()
	return p
}

// newLink creates a crate with an active reply link.
func (h *replyPublicHarness) newLink(name string) (store.Crate, replyLinkCreatedResponse) {
	h.t.Helper()
	var crate store.Crate
	decodeEnvironmentBody(h.t, h.want(http.StatusCreated, http.MethodPost, "/v1/crates", fmt.Sprintf(`{"name":%q}`, name)), &crate)
	created, _ := createReplyLinkAs(h.t, h.environmentHarness, crate.ID)
	return crate, created
}

// roomy raises every budget and table so a test meets no rate rule.
func roomy(limits *replyLinkLimits) {
	limits.sourceBudget, limits.pairBudget, limits.linkBudget = 1<<20, 1<<20, 1<<20
}

// post sends a public request from remote ("" keeps httptest's address).
func (h *replyPublicHarness) post(path, body, remote string, edit func(*http.Request)) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if remote != "" {
		request.RemoteAddr = remote
	}
	if edit != nil {
		edit(request)
	}
	return h.serve(request)
}

func replyMessageBody(link, messageType, text string) string {
	raw, err := json.Marshal(map[string]string{"link": link, "type": messageType, "text": text})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func replyFormBody(link string) string { return `{"link":` + quoteJSON(link) + `}` }

func quoteJSON(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func (h *replyPublicHarness) form(remote string) *httptest.ResponseRecorder {
	return h.post("/v1/reply/form", replyFormBody(h.link.Value), remote, nil)
}

func (h *replyPublicHarness) send(link, remote, text string) *httptest.ResponseRecorder {
	return h.post("/v1/reply/messages", replyMessageBody(link, store.ReplyMessageProblem, text), remote, nil)
}

func requireReplyStatus(t *testing.T, what string, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response.Code != status {
		t.Fatalf("%s: status=%d body=%s, want %d", what, response.Code, response.Body, status)
	}
}

// stored returns the reply messages the workspace read serves.
func (h *replyPublicHarness) stored() []map[string]any {
	h.t.Helper()
	var listed []map[string]any
	decodeEnvironmentBody(h.t, h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?no_environment=true", ""), &listed)
	return listed
}

// openedEvents counts the feedback_report.opened events of workspace alpha.
func (h *replyPublicHarness) openedEvents() []core.Event {
	h.t.Helper()
	events, err := h.st.ListEvents(h.ctx, "")
	if err != nil {
		h.t.Fatal(err)
	}
	var opened []core.Event
	for _, event := range events {
		if event.Kind == store.FeedbackReportOpenedEvent {
			opened = append(opened, event)
		}
	}
	return opened
}

// counts reads the counters of the two rules by link for source through
// the harness link, and of the rule by source address.
func (h *replyPublicHarness) counts(source, linkID string) (sources, pairs, links int) {
	h.set.mu.Lock()
	defer h.set.mu.Unlock()
	return h.set.sources.countOf(source), h.set.pairs.countOf(replyLinkPairKey(source, linkID)), h.set.links.countOf(linkID)
}

// unclaimed answers a POST to an unclaimed /v1 path through the same
// router, the answer a link that is not active must match (invariant 10).
func (h *replyPublicHarness) unclaimed() *httptest.ResponseRecorder {
	return h.post("/v1/reply-unclaimed", "", "", nil)
}

// requireLikeUnclaimed requires the answer of a link that is not active to
// equal the unclaimed path's in status, body, and headers.
func requireLikeUnclaimed(t *testing.T, what string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusNotFound || got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Fatalf("%s: status=%d body=%q, want %d %q", what, got.Code, got.Body, want.Code, want.Body)
	}
	if fmt.Sprint(got.Header()) != fmt.Sprint(want.Header()) {
		t.Fatalf("%s: headers=%v, want %v", what, got.Header(), want.Header())
	}
}

// TestFeedbackReplyLinkMount proves the mount: exactly the two public POST
// routes under /v1/reply, another method gets 405, and an unknown path
// under /v1/reply answers as any unclaimed /v1 path (component-reply-links
// Public surfaces; task item 1).
func TestFeedbackReplyLinkMount(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	var public []string
	if err := chi.Walk(h.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/v1/reply/") {
			public = append(public, method+" "+route)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(public)
	if !slices.Equal(public, []string{"POST /v1/reply/form", "POST /v1/reply/messages"}) {
		t.Fatalf("public routes = %v", public)
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		request := httptest.NewRequest(method, "/v1/reply/messages", strings.NewReader(replyFormBody(h.link.Value)))
		if response := h.serve(request); response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /v1/reply/messages = %d", method, response.Code)
		}
	}
	requireLikeUnclaimed(t, "POST /v1/reply/other", h.post("/v1/reply/other", replyFormBody(h.link.Value), "", nil), h.unclaimed())
	if calls := h.double.takeCalls(); len(calls) != 0 {
		t.Fatalf("a request that reached no public route read %v", calls)
	}
}

// TestFeedbackReplyLinkForm proves the form route: 200 with the crate's
// current name and nothing else under no-store, also when the body holds
// other members, and a read that counts against the rule by source address
// alone (invariants 7, 9, and 11).
func TestFeedbackReplyLinkForm(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	for _, body := range []string{
		replyFormBody(h.link.Value),
		`{"type":null,"other":[1,2],"link":` + quoteJSON(h.link.Value) + `,"text":{}}`,
	} {
		response := h.post("/v1/reply/form", body, "", nil)
		requireReplyStatus(t, "form", response, http.StatusOK)
		if got := response.Body.String(); got != `{"crate_name":"Replies"}`+"\n" {
			t.Fatalf("form body = %q", got)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q", got)
		}
	}
	h.want(http.StatusOK, http.MethodPatch, "/v1/crates/"+h.crate.ID, `{"name":"Spring fixes"}`)
	if got := h.form("").Body.String(); got != `{"crate_name":"Spring fixes"}`+"\n" {
		t.Fatalf("form after rename = %q", got)
	}
	if calls := h.double.takeCalls(); !slices.Equal(calls, []string{"ReplyLinkByDigest", "CrateNames", "ReplyLinkByDigest", "CrateNames", "ReplyLinkByDigest", "CrateNames"}) {
		t.Fatalf("form reads = %v", calls)
	}
	if ids := h.double.takeCrateIDs(); !slices.EqualFunc(ids, [][]string{{h.crate.ID}, {h.crate.ID}, {h.crate.ID}}, slices.Equal) {
		t.Fatalf("form name reads named %v, want the link's crate alone", ids)
	}
	source := replyLinkSourceKey("192.0.2.1")
	if sources, pairs, links := h.counts(source, h.link.ID); sources != 3 || pairs != 0 || links != 0 {
		t.Fatalf("after three forms: source=%d pair=%d link=%d, want 3 0 0", sources, pairs, links)
	}
	if stored := h.stored(); len(stored) != 0 {
		t.Fatalf("the form stored %v", stored)
	}
}

// TestFeedbackReplyLinkFormMissingCrate proves the form's answer when the
// crate read returns no crate for an active link. The answer is the store
// failure of DEC-105, not the answer of a link that is not active: the
// generic 500 without Retry-After or no-store, and a failure line with the
// fixed store_error class. The double hides the crate from this route only,
// so the link stays active, and the next form answers 200
// (component-reply-links invariants 7 and 17).
func TestFeedbackReplyLinkFormMissingCrate(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	logs := captureOAuthLogs(t)
	h.double.crateMissing = true
	response := h.form("")
	h.double.crateMissing = false
	requireReplyStatus(t, "missing crate", response, http.StatusInternalServerError)
	if got := response.Body.String(); got != "internal server error\n" {
		t.Fatalf("missing crate body = %q, want the generic 500", got)
	}
	if got := response.Header().Get("Retry-After"); got != "" {
		t.Fatalf("missing crate Retry-After = %q", got)
	}
	if got := response.Header().Get("Cache-Control"); got == "no-store" {
		t.Fatalf("missing crate Cache-Control = %q", got)
	}
	want := `workspace="alpha" crate="` + h.crate.ID + `" link="` + h.link.ID + `" outcome=store_failure request_id="`
	if written := logs.String(); !strings.Contains(written, want) || !strings.Contains(written, "failure=store_error") {
		t.Fatalf("no store_error line holding %s:\n%s", want, written)
	}
	if calls := h.double.takeCalls(); !slices.Equal(calls, []string{"ReplyLinkByDigest", "CrateNames"}) {
		t.Fatalf("missing crate reads = %v", calls)
	}
	if ids := h.double.takeCrateIDs(); !slices.EqualFunc(ids, [][]string{{h.crate.ID}}, slices.Equal) {
		t.Fatalf("missing crate name reads named %v, want the link's crate alone", ids)
	}
	response = h.form("")
	requireReplyStatus(t, "form after the missing crate", response, http.StatusOK)
	if got := response.Body.String(); got != `{"crate_name":"Replies"}`+"\n" {
		t.Fatalf("form after the missing crate = %q", got)
	}
}

// TestFeedbackReplyLinkMessageStored proves a valid message: 202 with an
// empty object, one stored report with no environment, the message type,
// the trimmed text, the reply link and crate, a confirmed link to the crate,
// the system as its actor, and one opened event, read back through the
// workspace route. A member's session cookie, personal access token, and
// workspace header gain nothing: the message is the system's, in the link's
// workspace, and the answers do not change (invariants 1, 8, and 14;
// component-feedback-reports invariant 35).
func TestFeedbackReplyLinkMessageStored(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	response := h.post("/v1/reply/messages", replyMessageBody(h.link.Value, store.ReplyMessageRequest, " \n Please add a dark mode.\t "), "", nil)
	requireReplyStatus(t, "message", response, http.StatusAccepted)
	if got := response.Body.String(); got != "{}\n" {
		t.Fatalf("message body = %q, want {}", got)
	}
	if calls := h.double.takeCalls(); !slices.Equal(calls, []string{"ReplyLinkByDigest", "RecordReplyMessage"}) {
		t.Fatalf("message calls = %v", calls)
	}
	// The same message with a member's credentials and another workspace.
	withCredentials := func(request *http.Request) {
		request.Header.Set("Authorization", "Bearer "+h.manager())
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
		request.Header.Set("X-Workspace-ID", "beta")
	}
	credentialed := h.post("/v1/reply/messages", replyMessageBody(h.link.Value, store.ReplyMessageProblem, "Signed in"), "", withCredentials)
	requireReplyStatus(t, "credentialed message", credentialed, http.StatusAccepted)
	if credentialed.Body.String() != "{}\n" || fmt.Sprint(credentialed.Header()) != fmt.Sprint(response.Header()) {
		t.Fatalf("credentialed answer = %v %q, want %v {}", credentialed.Header(), credentialed.Body, response.Header())
	}
	form := h.post("/v1/reply/form", replyFormBody(h.link.Value), "", withCredentials)
	if form.Code != http.StatusOK || form.Body.String() != `{"crate_name":"Replies"}`+"\n" {
		t.Fatalf("credentialed form = %d %q", form.Code, form.Body)
	}

	stored := h.stored()
	if len(stored) != 2 {
		t.Fatalf("stored = %v, want two reply messages", stored)
	}
	byType := map[string]map[string]any{}
	for _, report := range stored {
		byType[report["message_type"].(string)] = report
	}
	served := byType[store.ReplyMessageRequest]
	if served["environment"] != nil || served["summary"] != "Please add a dark mode." || served["kind"] != store.FeedbackReportMessage || served["in_inbox"] != true {
		t.Fatalf("served message = %v", served)
	}
	wantReply := map[string]any{"link_id": h.link.ID, "link_revoked": false, "crate": map[string]any{"id": h.crate.ID, "name": "Replies"}}
	if got, _ := json.Marshal(served["reply"]); string(got) != string(replyJSON(t, wantReply)) {
		t.Fatalf("reply = %s, want %s", got, replyJSON(t, wantReply))
	}
	links, _ := served["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["state"] != store.FeedbackReportLinkConfirmed || links[0].(map[string]any)["crate"].(map[string]any)["id"] != h.crate.ID {
		t.Fatalf("links = %v", served["links"])
	}
	system := store.SystemActor()
	for _, report := range stored {
		record, err := h.st.GetFeedbackReport(h.ctx, report["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if record.Origin.Actor != system.ID || record.Origin.Source != store.FeedbackSourceReplyLink || record.Origin.Label != h.link.ID {
			t.Fatalf("origin of %s = %+v, want the system through %s", record.ID, record.Origin, h.link.ID)
		}
	}
	opened := h.openedEvents()
	if len(opened) != 2 {
		t.Fatalf("opened events = %d, want 2", len(opened))
	}
	for _, event := range opened {
		if event.ActorID != system.ID || event.ActorRole != system.Role {
			t.Fatalf("opened event actor = %s %s, want the system", event.ActorID, event.ActorRole)
		}
	}
	// Workspace beta holds nothing.
	for _, state := range []string{store.FeedbackReportOpen, store.FeedbackReportClosed} {
		beta, err := h.st.ListFeedbackReports(h.betaCtx, store.FeedbackReportQuery{State: state, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if beta.Total != 0 {
			t.Fatalf("workspace beta holds %v", beta.Reports)
		}
	}
}

// TestFeedbackReplyLinkNotActive proves invariant 10: on both routes, a
// body with no well-formed link value, an unknown value, and a revoked link
// answer as a POST to an unclaimed /v1 path in status, body, and every
// header, where only the values of Date and Server-Timing may differ. It
// runs through a real HTTP server, so Date is present, over the volatile
// path and over a measured store that writes Server-Timing. An unknown value
// and a revoked link make the same one read, and a malformed one makes
// none. Nothing is stored.
func TestFeedbackReplyLinkNotActive(t *testing.T) {
	t.Parallel()
	for _, measured := range []dbmetrics.Capability{0, allMetrics} {
		t.Run(fmt.Sprintf("capability=%d", measured), func(t *testing.T) {
			t.Parallel()
			h := newReplyPublicHarness(t, measured, roomy)
			active := h.link.Value
			other, replaced := h.newLink("Other")
			revoked := replaced.Value
			h.want(http.StatusNoContent, http.MethodDelete, replyLinkPath(other.ID), "")
			unknown, _, err := store.MintReplyLink("crate", "user", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(h.handler)
			t.Cleanup(server.Close)
			do := func(path, body string) (*http.Response, []byte) {
				t.Helper()
				response, err := http.Post(server.URL+path, "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				raw, err := io.ReadAll(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				return response, raw
			}
			want, wantBody := do("/v1/reply-unclaimed", "")
			if want.StatusCode != http.StatusNotFound {
				t.Fatalf("unclaimed = %d", want.StatusCode)
			}
			_, hasTiming := want.Header["Server-Timing"]
			if hasTiming != (measured != 0) {
				t.Fatalf("unclaimed Server-Timing present=%v with capability %d", hasTiming, measured)
			}
			fields := `,"type":"problem","text":"hello"`
			cases := []struct {
				name, body string
				reads      int
			}{
				{"empty body", "", 0},
				{"not JSON", "hello", 0},
				{"JSON string", `"` + active + `"`, 0},
				{"JSON array", `[{"link":"` + active + `"}]`, 0},
				{"trailing data", `{"link":"` + active + `"` + fields + `}x`, 0},
				{"two objects", `{"link":"` + active + `"}{}`, 0},
				{"truncated", `{"link":"` + active + `"`, 0},
				{"absent", `{"type":"problem","text":"hello"}`, 0},
				{"null", `{"link":null` + fields + `}`, 0},
				{"repeated", `{"link":"` + active + `","link":"` + active + `"` + fields + `}`, 0},
				{"number", `{"link":42` + fields + `}`, 0},
				{"object", `{"link":{"value":"` + active + `"}` + fields + `}`, 0},
				{"malformed", `{"link":"cv_reply_reply_short"` + fields + `}`, 0},
				{"longer", `{"link":"` + active + `A"` + fields + `}`, 0},
				{"unknown", `{"link":"` + unknown.Value + `"` + fields + `}`, 1},
				{"revoked", `{"link":"` + revoked + `"` + fields + `}`, 1},
			}
			for _, path := range []string{"/v1/reply/form", "/v1/reply/messages"} {
				for _, c := range cases {
					got, gotBody := do(path, c.body)
					if got.StatusCode != http.StatusNotFound || !bytes.Equal(gotBody, wantBody) {
						t.Fatalf("%s %s: %d %q, want 404 %q", path, c.name, got.StatusCode, gotBody, wantBody)
					}
					if len(got.Header) != len(want.Header) {
						t.Fatalf("%s %s: headers %v, want %v", path, c.name, got.Header, want.Header)
					}
					for name, values := range want.Header {
						gotValues, ok := got.Header[name]
						if !ok {
							t.Fatalf("%s %s: no %s header", path, c.name, name)
						}
						if name != "Date" && name != "Server-Timing" && !slices.Equal(gotValues, values) {
							t.Fatalf("%s %s: %s=%v, want %v", path, c.name, name, gotValues, values)
						}
					}
					calls := h.double.takeCalls()
					if len(calls) != c.reads || (c.reads == 1 && calls[0] != "ReplyLinkByDigest") {
						t.Fatalf("%s %s: reads %v, want %d lookup", path, c.name, calls, c.reads)
					}
				}
			}
			if stored := h.stored(); len(stored) != 0 {
				t.Fatalf("a link that is not active stored %v", stored)
			}
			if opened := h.openedEvents(); len(opened) != 0 {
				t.Fatalf("a link that is not active appended %v", opened)
			}
		})
	}
}

// TestFeedbackReplyLinkCheckOrder pairs failures at each step of the order
// of invariant 9: the rule by source address before the size of the body,
// the size before the link for a declared and a streamed body, the link
// before the other fields, the fields before the rules by link, and the
// rules by link before the write. It proves that the form shares only the
// rule by source address and that a message with bad fields spends neither
// rule by link.
func TestFeedbackReplyLinkCheckOrder(t *testing.T) {
	t.Parallel()
	oversize := `{"link":"x","text":"` + strings.Repeat("a", replyLinkBodyLimit) + `"}`
	streamed := func(request *http.Request) {
		request.ContentLength = -1
		request.Body = io.NopCloser(strings.NewReader(oversize))
	}
	t.Run("source before size", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) { roomy(limits); limits.sourceBudget = 1 })
		requireReplyStatus(t, "first", h.form(""), http.StatusOK)
		// Each request is past the source budget and over the size bound,
		// declared or streamed: the source rule answers.
		for _, path := range []string{"/v1/reply/form", "/v1/reply/messages"} {
			requireReplyStatus(t, path+" oversize past the source budget", h.post(path, oversize, "", nil), http.StatusTooManyRequests)
			requireReplyStatus(t, path+" streamed oversize past the source budget", h.post(path, "", "", streamed), http.StatusTooManyRequests)
		}
		if calls := h.double.takeCalls(); !slices.Equal(calls, []string{"ReplyLinkByDigest", "CrateNames"}) {
			t.Fatalf("reads = %v", calls)
		}
	})
	t.Run("size before link", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, roomy)
		for _, path := range []string{"/v1/reply/form", "/v1/reply/messages"} {
			response := h.post(path, oversize, "", nil)
			requireReplyStatus(t, path+" declared", response, http.StatusRequestEntityTooLarge)
			requireReplyStatus(t, path+" streamed", h.post(path, "", "", streamed), http.StatusRequestEntityTooLarge)
			// A body of exactly 16 KiB is read, and its link is judged.
			exact := `{"link":"x","pad":"` + strings.Repeat("a", replyLinkBodyLimit-len(`{"link":"x","pad":""}`)) + `"}`
			if len(exact) != replyLinkBodyLimit {
				t.Fatalf("exact body is %d bytes", len(exact))
			}
			requireLikeUnclaimed(t, path+" exact size", h.post(path, exact, "", nil), h.unclaimed())
		}
		if calls := h.double.takeCalls(); len(calls) != 0 {
			t.Fatalf("reads = %v", calls)
		}
	})
	t.Run("link before fields", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, roomy)
		unknown, _, _ := store.MintReplyLink("crate", "user", time.Now())
		// A new link for the crate revokes the harness link.
		revoked := h.link.Value
		createReplyLinkAs(t, h.environmentHarness, h.crate.ID)
		// Each body has a link that is not active and fields that are not
		// valid: the link answers.
		for _, body := range []string{
			`{"link":"` + unknown.Value + `","type":"other","extra":1}`,
			`{"link":"` + revoked + `","type":null,"text":""}`,
			`{"link":null,"type":null}`,
			`{"extra":1}`,
		} {
			requireLikeUnclaimed(t, body, h.post("/v1/reply/messages", body, "", nil), h.unclaimed())
		}
	})
	t.Run("fields before link rules and rules before write", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) { roomy(limits); limits.pairBudget, limits.linkBudget = 1, 1 })
		a, b := replyLinkSourceKey("192.0.2.1"), replyLinkSourceKey("192.0.2.2")
		badFields := `{"link":"` + h.link.Value + `","type":"other","text":"x"}`
		// Bad fields spend neither rule by link.
		for i := 0; i < 3; i++ {
			requireReplyStatus(t, "bad fields", h.post("/v1/reply/messages", badFields, "", nil), http.StatusBadRequest)
		}
		if _, pairs, links := h.counts(a, h.link.ID); pairs != 0 || links != 0 {
			t.Fatalf("bad fields counted: pair=%d link=%d", pairs, links)
		}
		requireReplyStatus(t, "first message", h.send(h.link.Value, "", "one"), http.StatusAccepted)
		h.double.takeCalls()
		// Fields versus the rules by link: the pair budget of a and the
		// link's budget are spent, so a valid message of a, and one of b,
		// would meet a rate rule; with bad fields the fields answer.
		requireReplyStatus(t, "bad fields, spent pair", h.post("/v1/reply/messages", `{"link":"`+h.link.Value+`","type":"problem"}`, "", nil), http.StatusBadRequest)
		requireReplyStatus(t, "bad fields, spent link", h.post("/v1/reply/messages", badFields, "192.0.2.2:1", nil), http.StatusBadRequest)
		// The rules by link versus the write: the write would fail with a
		// retryable error, and a rate rule refuses first, so the answer is
		// 429, not 503, and the write is never called.
		h.double.recordErr = store.ErrRetryable
		requireReplyStatus(t, "spent pair, failing write", h.send(h.link.Value, "", "two"), http.StatusTooManyRequests)
		requireReplyStatus(t, "spent link, failing write", h.send(h.link.Value, "192.0.2.2:1", "three"), http.StatusTooManyRequests)
		h.double.recordErr = nil
		// With a write that would succeed the answer is the same.
		requireReplyStatus(t, "spent pair", h.send(h.link.Value, "", "four"), http.StatusTooManyRequests)
		if calls := h.double.takeCalls(); !slices.Equal(calls, []string{"ReplyLinkByDigest", "ReplyLinkByDigest", "ReplyLinkByDigest", "ReplyLinkByDigest", "ReplyLinkByDigest"}) {
			t.Fatalf("calls = %v, want lookups and no write", calls)
		}
		if _, pairs, links := h.counts(a, h.link.ID); pairs != 1 || links != 1 {
			t.Fatalf("counts of a after refusals: pair=%d link=%d, want 1 1", pairs, links)
		}
		if _, pairs, _ := h.counts(b, h.link.ID); pairs != 0 {
			t.Fatalf("counts of b after refusals: pair=%d, want 0", pairs)
		}
		// The form shares only the rule by source address.
		requireReplyStatus(t, "form", h.form(""), http.StatusOK)
		if sources, pairs, links := h.counts(a, h.link.ID); sources != 8 || pairs != 1 || links != 1 {
			t.Fatalf("after the form: source=%d pair=%d link=%d, want 8 1 1", sources, pairs, links)
		}
		if stored := h.stored(); len(stored) != 1 {
			t.Fatalf("stored = %d, want 1", len(stored))
		}
	})
}

// TestFeedbackReplyLinkFieldRefusals proves invariant 8: each field refusal
// answers 400 invalid_message with its field and a message that repeats no
// submitted value, and stores nothing. A text of 1 and of 2,000 characters
// after the white space at its ends is removed is stored, trimmed.
func TestFeedbackReplyLinkFieldRefusals(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	link := `{"link":"` + h.link.Value + `"`
	cases := []struct {
		name, rest, field string
	}{
		{"unknown member", `,"type":"problem","text":"hi","MARKfield":"MARK"`, "body"},
		{"type absent", `,"text":"hi"`, "type"},
		{"type repeated", `,"type":"problem","type":"problem","text":"hi"`, "type"},
		{"type null", `,"type":null,"text":"hi"`, "type"},
		{"type empty", `,"type":"","text":"hi"`, "type"},
		{"type number", `,"type":7,"text":"hi"`, "type"},
		{"type unknown", `,"type":"MARK","text":"hi"`, "type"},
		{"text absent", `,"type":"problem"`, "text"},
		{"text repeated", `,"type":"problem","text":"MARK","text":"MARK"`, "text"},
		{"text null", `,"type":"problem","text":null`, "text"},
		{"text empty", `,"type":"problem","text":""`, "text"},
		{"text white space", `,"type":"problem","text":" \n\t\u00a0\u2003 "`, "text"},
		{"text array", `,"type":"problem","text":["MARK"]`, "text"},
		{"text NUL", `,"type":"problem","text":"MARK\u0000"`, "text"},
		{"text half surrogate", `,"type":"problem","text":"MARK\ud800"`, "text"},
		{"text invalid UTF-8", `,"type":"problem","text":"MARK` + "\xff" + `"`, "text"},
		{"text too long", `,"type":"problem","text":"` + strings.Repeat("M", store.ReplyMessageSummaryMax+1) + `"`, "text"},
		{"text too long in runes", `,"type":"problem","text":" ` + strings.Repeat("é", store.ReplyMessageSummaryMax+1) + ` "`, "text"},
	}
	for _, c := range cases {
		response := h.post("/v1/reply/messages", link+c.rest+"}", "", nil)
		requireReplyStatus(t, c.name, response, http.StatusBadRequest)
		var body map[string]string
		decodeEnvironmentBody(t, response, &body)
		if body["error"] != "invalid_message" || body["field"] != c.field || body["message"] == "" || len(body) != 3 {
			t.Fatalf("%s: body = %v, want invalid_message on %s", c.name, body, c.field)
		}
		if strings.Contains(response.Body.String(), "MARK") || strings.Contains(response.Body.String(), "MMMM") {
			t.Fatalf("%s: the refusal repeats a submitted value: %s", c.name, response.Body)
		}
	}
	if stored := h.stored(); len(stored) != 0 {
		t.Fatalf("refusals stored %v", stored)
	}
	if opened := h.openedEvents(); len(opened) != 0 {
		t.Fatalf("refusals appended %v", opened)
	}
	longest := strings.Repeat("é", store.ReplyMessageSummaryMax)
	for _, text := range []string{"\u2003x\n", "\t " + longest + " \n"} {
		requireReplyStatus(t, "boundary", h.post("/v1/reply/messages", replyMessageBody(h.link.Value, store.ReplyMessageProblem, text), "", nil), http.StatusAccepted)
	}
	summaries := []string{}
	for _, report := range h.stored() {
		summaries = append(summaries, report["summary"].(string))
	}
	slices.Sort(summaries)
	if !slices.Equal(summaries, []string{"x", longest}) {
		t.Fatalf("stored summaries have %d entries", len(summaries))
	}
}

// TestFeedbackReplyLinkRateRules crosses each of the three rate rules at the
// production budgets and at the exact end of its window: 20 requests a
// minute for one source address over both routes, 5 messages an hour for
// one source address through one link, and 20 messages an hour for one
// link. A refused request stores nothing and counts against no rule. The
// three refusals and the limit of 50 give one 429 with the same body and
// Retry-After (invariant 11).
func TestFeedbackReplyLinkRateRules(t *testing.T) {
	t.Parallel()
	type refusal struct {
		body, retry string
	}
	refusals := map[string]refusal{}
	var mu sync.Mutex
	keep := func(t *testing.T, name string, response *httptest.ResponseRecorder) {
		t.Helper()
		requireReplyStatus(t, name, response, http.StatusTooManyRequests)
		mu.Lock()
		defer mu.Unlock()
		refusals[name] = refusal{body: response.Body.String(), retry: response.Header().Get("Retry-After")}
	}
	t.Run("source", func(t *testing.T) {
		h := newReplyPublicHarness(t, 0, nil)
		// Messages and forms count together: the pair budget allows five
		// messages, and forms make up the rest.
		for i := 0; i < replyLinkSourceBudget; i++ {
			if i < replyLinkPairBudget {
				requireReplyStatus(t, "message", h.send(h.link.Value, "", fmt.Sprintf("m%d", i)), http.StatusAccepted)
			} else {
				requireReplyStatus(t, "form", h.form(""), http.StatusOK)
			}
		}
		h.clock.advance(replyLinkSourceWindow - time.Nanosecond)
		keep(t, "source", h.form(""))
		requireReplyStatus(t, "message past the source budget", h.send(h.link.Value, "", "late"), http.StatusTooManyRequests)
		if sources, _, _ := h.counts(replyLinkSourceKey("192.0.2.1"), h.link.ID); sources != replyLinkSourceBudget {
			t.Fatalf("a refused request counted: %d", sources)
		}
		requireReplyStatus(t, "another source", h.form("192.0.2.2:1"), http.StatusOK)
		h.clock.advance(time.Nanosecond)
		requireReplyStatus(t, "after the window", h.form(""), http.StatusOK)
		if stored := h.stored(); len(stored) != replyLinkPairBudget {
			t.Fatalf("stored %d, want %d", len(stored), replyLinkPairBudget)
		}
	})
	t.Run("source through link", func(t *testing.T) {
		h := newReplyPublicHarness(t, 0, nil)
		for i := 0; i < replyLinkPairBudget; i++ {
			requireReplyStatus(t, "message", h.send(h.link.Value, "", fmt.Sprintf("m%d", i)), http.StatusAccepted)
		}
		h.clock.advance(replyLinkPairWindow - time.Nanosecond)
		keep(t, "pair", h.send(h.link.Value, "", "refused"))
		requireReplyStatus(t, "another source", h.send(h.link.Value, "192.0.2.2:1", "other"), http.StatusAccepted)
		_, otherLink := h.newLink("Other")
		requireReplyStatus(t, "another link", h.send(otherLink.Value, "", "elsewhere"), http.StatusAccepted)
		if _, pairs, links := h.counts(replyLinkSourceKey("192.0.2.1"), h.link.ID); pairs != replyLinkPairBudget || links != replyLinkPairBudget+1 {
			t.Fatalf("pair=%d link=%d after the refusal", pairs, links)
		}
		h.clock.advance(time.Nanosecond)
		requireReplyStatus(t, "after the window", h.send(h.link.Value, "", "again"), http.StatusAccepted)
		if stored := h.stored(); len(stored) != replyLinkPairBudget+3 {
			t.Fatalf("stored %d", len(stored))
		}
	})
	t.Run("link", func(t *testing.T) {
		h := newReplyPublicHarness(t, 0, nil)
		for i := 0; i < replyLinkLinkBudget; i++ {
			source := fmt.Sprintf("192.0.2.%d:1", 10+i/replyLinkPairBudget)
			requireReplyStatus(t, "message", h.send(h.link.Value, source, fmt.Sprintf("m%d", i)), http.StatusAccepted)
		}
		h.clock.advance(replyLinkLinkWindow - time.Nanosecond)
		keep(t, "link", h.send(h.link.Value, "192.0.2.99:1", "refused"))
		if _, pairs, links := h.counts(replyLinkSourceKey("192.0.2.99"), h.link.ID); pairs != 0 || links != replyLinkLinkBudget {
			t.Fatalf("pair=%d link=%d after the refusal", pairs, links)
		}
		h.clock.advance(time.Nanosecond)
		requireReplyStatus(t, "after the window", h.send(h.link.Value, "192.0.2.99:1", "again"), http.StatusAccepted)
		if stored := h.stored(); len(stored) != replyLinkLinkBudget+1 {
			t.Fatalf("stored %d", len(stored))
		}
	})
	t.Run("limit of 50", func(t *testing.T) {
		h := newReplyPublicHarness(t, 0, roomy)
		for i := 0; i < store.MaxReplyMessagesInInbox; i++ {
			h.clock.advance(time.Second)
			if _, err := h.double.messages.RecordReplyMessage(h.ctx, store.ReplyMessage{LinkID: h.link.ID, Type: store.ReplyMessageProblem, Text: fmt.Sprintf("m%d", i), ArrivedAt: h.clock.Now()}); err != nil {
				t.Fatal(err)
			}
		}
		keep(t, "limit", h.send(h.link.Value, "", "one too many"))
		if stored := h.stored(); len(stored) != store.MaxReplyMessagesInInbox {
			t.Fatalf("stored %d", len(stored))
		}
		if opened := h.openedEvents(); len(opened) != store.MaxReplyMessagesInInbox {
			t.Fatalf("opened %d", len(opened))
		}
	})
	if len(refusals) != 4 {
		t.Fatalf("refusals = %v", refusals)
	}
	want := refusals["source"]
	if want.retry == "" || !strings.Contains(want.body, "too_many_requests") {
		t.Fatalf("source refusal = %+v", want)
	}
	for name, got := range refusals {
		if got != want {
			t.Fatalf("%s refusal = %+v, want %+v", name, got, want)
		}
	}
}

// TestFeedbackReplyLinkSourceAddress proves the key of the rule by source
// address: an IPv6 address counts by its first 64 bits, an IPv4-mapped
// address counts as its IPv4 address, a proxy that CONVEYOR_TRUSTED_PROXIES
// does not name gives every sender its own address whatever X-Forwarded-For
// says, and a named proxy gives each forwarded client its own key
// (invariant 12).
func TestFeedbackReplyLinkSourceAddress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ address, want string }{
		{"192.0.2.7", "192.0.2.7"},
		{"::ffff:192.0.2.7", "192.0.2.7"},
		{"2001:db8:1:2::1", "2001:db8:1:2::/64"},
		{"2001:db8:1:2:ffff:ffff:ffff:ffff", "2001:db8:1:2::/64"},
		{"fe80::1%eth0", "fe80::/64"},
		{"peer:unix", "peer:unix"},
	} {
		if got := replyLinkSourceKey(c.address); got != c.want {
			t.Fatalf("replyLinkSourceKey(%q) = %q, want %q", c.address, got, c.want)
		}
	}
	h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) { roomy(limits); limits.sourceBudget = 1 })
	requireReplyStatus(t, "first in the /64", h.form("[2001:db8:1:2::1]:5000"), http.StatusOK)
	requireReplyStatus(t, "second in the /64", h.form("[2001:db8:1:2:ffff::9]:6000"), http.StatusTooManyRequests)
	requireReplyStatus(t, "another /64", h.form("[2001:db8:1:3::1]:5000"), http.StatusOK)
	requireReplyStatus(t, "mapped", h.form("[::ffff:192.0.2.7]:1"), http.StatusOK)
	requireReplyStatus(t, "same IPv4", h.form("192.0.2.7:2"), http.StatusTooManyRequests)
	forwarded := func(client string) func(*http.Request) {
		return func(request *http.Request) { request.Header.Set("X-Forwarded-For", client) }
	}
	formFrom := func(peer, client string) *httptest.ResponseRecorder {
		return h.post("/v1/reply/form", replyFormBody(h.link.Value), peer, forwarded(client))
	}
	requireReplyStatus(t, "untrusted proxy", formFrom("198.51.100.9:1", "203.0.113.1"), http.StatusOK)
	requireReplyStatus(t, "untrusted proxy, another client", formFrom("198.51.100.9:1", "203.0.113.2"), http.StatusTooManyRequests)
	h.server.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	requireReplyStatus(t, "trusted proxy", formFrom("198.51.100.10:1", "203.0.113.1"), http.StatusOK)
	requireReplyStatus(t, "trusted proxy, another client", formFrom("198.51.100.10:1", "203.0.113.2"), http.StatusOK)
	requireReplyStatus(t, "trusted proxy, same client", formFrom("198.51.100.10:1", "203.0.113.2"), http.StatusTooManyRequests)
}

// TestFeedbackReplyLinkWindowTable proves the table rule of invariant 12 on
// one table: a window that has ended holds no place, the end is exact, a
// live window is never evicted, and a full table refuses only a new key.
func TestFeedbackReplyLinkWindowTable(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	table := newReplyLinkWindows(2, time.Minute, 2)
	judge := func(key string, at time.Time) replyLinkJudgement {
		table.expire(at)
		judgement := table.judge(key)
		if judgement == replyLinkAdmitted {
			table.add(key, at)
		}
		return judgement
	}
	steps := []struct {
		key  string
		at   time.Duration
		want replyLinkJudgement
	}{
		{"a", 0, replyLinkAdmitted},
		{"b", 10 * time.Second, replyLinkAdmitted},
		{"c", 20 * time.Second, replyLinkFull},
		{"a", 30 * time.Second, replyLinkAdmitted},
		{"a", 40 * time.Second, replyLinkSpent},
		{"c", time.Minute - time.Nanosecond, replyLinkFull},
		{"c", time.Minute, replyLinkAdmitted},
		{"b", time.Minute + 5*time.Second, replyLinkAdmitted},
		{"d", time.Minute + 9*time.Second, replyLinkFull},
		{"d", time.Minute + 10*time.Second, replyLinkAdmitted},
		{"a", time.Minute + 11*time.Second, replyLinkFull},
	}
	for i, step := range steps {
		if got := judge(step.key, start.Add(step.at)); got != step.want {
			t.Fatalf("step %d (%s at %s) = %d, want %d", i, step.key, step.at, got, step.want)
		}
	}
	if len(table.counts) != 2 || len(table.ends) != 2 {
		t.Fatalf("table holds %d keys and %d ends", len(table.counts), len(table.ends))
	}
}

// TestFeedbackReplyLinkFullTables proves the full tables through the route:
// a new key in a full table answers 503 and recovers when a window ends; the
// rule for one source through one link is judged before the rule for the
// link in both pairings of a spent budget with a full table; and neither
// refusal changes either counter of the rules by link (invariants 11 and
// 12).
func TestFeedbackReplyLinkFullTables(t *testing.T) {
	t.Parallel()
	t.Run("source table", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) { roomy(limits); limits.sourceKeys = 2 })
		requireReplyStatus(t, "a", h.form("192.0.2.1:1"), http.StatusOK)
		requireReplyStatus(t, "b", h.form("192.0.2.2:1"), http.StatusOK)
		full := h.form("192.0.2.3:1")
		requireReplyStatus(t, "c", full, http.StatusServiceUnavailable)
		if full.Header().Get("Retry-After") == "" || !strings.Contains(full.Body.String(), `"busy"`) {
			t.Fatalf("full table answer = %v %s", full.Header(), full.Body)
		}
		requireReplyStatus(t, "a again", h.form("192.0.2.1:1"), http.StatusOK)
		h.clock.advance(replyLinkSourceWindow)
		requireReplyStatus(t, "c after the window", h.form("192.0.2.3:1"), http.StatusOK)
	})
	t.Run("spent pair before full link table", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) {
			roomy(limits)
			limits.pairBudget, limits.linkKeys, limits.linkWindow = 1, 1, time.Minute
		})
		_, second := h.newLink("Second")
		_, third := h.newLink("Third")
		a, b := replyLinkSourceKey("192.0.2.1"), replyLinkSourceKey("192.0.2.2")
		requireReplyStatus(t, "a through the first", h.send(h.link.Value, "192.0.2.1:1", "one"), http.StatusAccepted)
		h.clock.advance(time.Minute)
		requireReplyStatus(t, "b through the second", h.send(second.Value, "192.0.2.2:1", "two"), http.StatusAccepted)
		// a's pair is spent, and the first link is a new key of a full
		// link table: the pair rule answers.
		requireReplyStatus(t, "spent pair, full link table", h.send(h.link.Value, "192.0.2.1:1", "three"), http.StatusTooManyRequests)
		if _, pairs, links := h.counts(a, h.link.ID); pairs != 1 || links != 0 {
			t.Fatalf("first link counters pair=%d link=%d", pairs, links)
		}
		if _, pairs, links := h.counts(b, second.ID); pairs != 1 || links != 1 {
			t.Fatalf("second link counters pair=%d link=%d", pairs, links)
		}
		// A new pair through a new link meets the full link table.
		requireReplyStatus(t, "full link table", h.send(third.Value, "192.0.2.2:1", "four"), http.StatusServiceUnavailable)
		if _, pairs, links := h.counts(b, third.ID); pairs != 0 || links != 0 {
			t.Fatalf("third link counters pair=%d link=%d after 503", pairs, links)
		}
		h.clock.advance(time.Minute)
		requireReplyStatus(t, "after the window", h.send(third.Value, "192.0.2.2:1", "five"), http.StatusAccepted)
		if stored := h.stored(); len(stored) != 3 {
			t.Fatalf("stored %d, want 3", len(stored))
		}
	})
	t.Run("full pair table before spent link", func(t *testing.T) {
		t.Parallel()
		h := newReplyPublicHarness(t, 0, func(limits *replyLinkLimits) {
			roomy(limits)
			limits.linkBudget, limits.pairKeys, limits.pairWindow = 1, 1, time.Minute
		})
		_, second := h.newLink("Second")
		_, third := h.newLink("Third")
		c := replyLinkSourceKey("192.0.2.3")
		requireReplyStatus(t, "a through the first", h.send(h.link.Value, "192.0.2.1:1", "one"), http.StatusAccepted)
		h.clock.advance(time.Minute)
		requireReplyStatus(t, "b through the second", h.send(second.Value, "192.0.2.2:1", "two"), http.StatusAccepted)
		// The first link's budget is spent, and c's pair is a new key of a
		// full pair table: the pair rule answers.
		requireReplyStatus(t, "full pair table, spent link", h.send(h.link.Value, "192.0.2.3:1", "three"), http.StatusServiceUnavailable)
		if _, pairs, links := h.counts(c, h.link.ID); pairs != 0 || links != 1 {
			t.Fatalf("first link counters pair=%d link=%d", pairs, links)
		}
		h.clock.advance(time.Minute)
		requireReplyStatus(t, "spent link after the pair window", h.send(h.link.Value, "192.0.2.3:1", "four"), http.StatusTooManyRequests)
		if _, pairs, links := h.counts(c, h.link.ID); pairs != 0 || links != 1 {
			t.Fatalf("first link counters pair=%d link=%d after 429", pairs, links)
		}
		requireReplyStatus(t, "a new pair and link", h.send(third.Value, "192.0.2.3:1", "five"), http.StatusAccepted)
		if stored := h.stored(); len(stored) != 3 {
			t.Fatalf("stored %d, want 3", len(stored))
		}
	})
}

// TestFeedbackReplyLinkWriteRefusals proves the answers of the write: a link
// revoked between the first check and the write answers as a link that is
// not active and leaves no record or event; a retryable store call answers
// 503 retryable with Retry-After; and any other failure answers 500 with no
// store text (invariants 5 and 10; component-persistence invariant 8;
// DEC-105).
func TestFeedbackReplyLinkWriteRefusals(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	h.double.beforeRecord = func() {
		if _, err := h.double.links.RevokeReplyLink(h.ctx, h.crate.ID); err != nil {
			t.Error(err)
		}
	}
	requireLikeUnclaimed(t, "revoked before the write", h.send(h.link.Value, "", "late"), h.unclaimed())
	h.double.beforeRecord = nil
	if stored := h.stored(); len(stored) != 0 {
		t.Fatalf("a revoked link stored %v", stored)
	}
	if opened := h.openedEvents(); len(opened) != 0 {
		t.Fatalf("a revoked link appended %v", opened)
	}
	_, link := h.newLink("Second")
	for _, c := range []struct {
		name string
		set  func(error)
		send func() *httptest.ResponseRecorder
	}{
		{"message write", func(err error) { h.double.recordErr = err }, func() *httptest.ResponseRecorder { return h.send(link.Value, "", "MARK") }},
		{"message lookup", func(err error) { h.double.digestErr = err }, func() *httptest.ResponseRecorder { return h.send(link.Value, "", "MARK") }},
		{"form lookup", func(err error) { h.double.digestErr = err }, func() *httptest.ResponseRecorder {
			return h.post("/v1/reply/form", replyFormBody(link.Value), "", nil)
		}},
		{"form crate read", func(err error) { h.double.crateErr = err }, func() *httptest.ResponseRecorder {
			return h.post("/v1/reply/form", replyFormBody(link.Value), "", nil)
		}},
	} {
		c.set(fmt.Errorf("busy: %w", store.ErrRetryable))
		response := c.send()
		requireReplyStatus(t, c.name+" retryable", response, http.StatusServiceUnavailable)
		if response.Header().Get("Retry-After") == "" || !strings.Contains(response.Body.String(), `"retryable"`) {
			t.Fatalf("%s retryable = %v %s", c.name, response.Header(), response.Body)
		}
		c.set(errors.New("MARK store text"))
		response = c.send()
		requireReplyStatus(t, c.name+" failure", response, http.StatusInternalServerError)
		if strings.Contains(response.Body.String(), "MARK") {
			t.Fatalf("%s failure repeats store text: %s", c.name, response.Body)
		}
		c.set(nil)
	}
	if stored := h.stored(); len(stored) != 0 {
		t.Fatalf("failures stored %v", stored)
	}
}

// TestFeedbackReplyLinkRouterStepsFirst proves that the router's steps for
// every request come before the route's checks: an environment key and an
// OAuth token are refused before either handler runs, so no rate rule
// counts and no store read happens (invariant 9; component-http-api
// invariants 1 and 4).
func TestFeedbackReplyLinkRouterStepsFirst(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	environment := h.create(`{"name":"production"}`)
	key := h.issue(environment.ID)
	for _, bearer := range []string{key.Value, "cv_" + string(core.OAuthCredentialAccess) + "_abc_def"} {
		for _, path := range []string{"/v1/reply/form", "/v1/reply/messages"} {
			response := h.post(path, replyMessageBody(h.link.Value, store.ReplyMessageProblem, "hello"), "", func(request *http.Request) {
				request.Header.Set("Authorization", "Bearer "+bearer)
			})
			requireReplyStatus(t, path, response, http.StatusUnauthorized)
		}
	}
	if calls := h.double.takeCalls(); len(calls) != 0 {
		t.Fatalf("a refused credential reached a handler: %v", calls)
	}
	if sources, pairs, links := h.counts(replyLinkSourceKey("192.0.2.1"), h.link.ID); sources != 0 || pairs != 0 || links != 0 {
		t.Fatalf("a refused credential counted: %d %d %d", sources, pairs, links)
	}
}

// TestFeedbackReplyLinkLogs proves invariant 17 for requests made as the
// page makes them, with the value and the text only in the JSON body: no
// access log line and no other log line holds the link value or the message
// text, and the reply-link line names the link's ID and an outcome.
func TestFeedbackReplyLinkLogs(t *testing.T) {
	h := newReplyPublicHarness(t, 0, roomy)
	logs := captureOAuthLogs(t)
	const text = "LOGMARK private words from a person"
	requireReplyStatus(t, "form", h.form(""), http.StatusOK)
	requireReplyStatus(t, "message", h.send(h.link.Value, "", text), http.StatusAccepted)
	requireReplyStatus(t, "refused field", h.post("/v1/reply/messages", `{"link":"`+h.link.Value+`","type":"other","text":"`+text+`"}`, "", nil), http.StatusBadRequest)
	other, revoked := h.newLink("Other")
	h.want(http.StatusNoContent, http.MethodDelete, replyLinkPath(other.ID), "")
	requireLikeUnclaimed(t, "revoked", h.send(revoked.Value, "", text), h.unclaimed())

	// Each other line the two handlers write: a store failure at the
	// lookup, at the crate read, and at the write, where the backend's
	// error text repeats the submitted text and the link value, and the
	// write's two refusals, whose errors carry the same text. Each line
	// names only the workspace, the crate, the link, and an outcome, and a
	// failure line adds the request ID and a fixed class.
	leak := errors.New("backend says: " + text + " via " + h.link.Value)
	cases := []struct {
		name, want string
		set        func()
		send       func() *httptest.ResponseRecorder
		status     int
	}{
		{"lookup failure", `workspace="" crate="" link="" outcome=store_failure request_id="`, func() { h.double.digestErr = leak },
			func() *httptest.ResponseRecorder { return h.send(h.link.Value, "", text) }, http.StatusInternalServerError},
		{"crate read failure", `workspace="alpha" crate="` + h.crate.ID + `" link="` + h.link.ID + `" outcome=store_failure request_id="`, func() { h.double.crateErr = leak },
			func() *httptest.ResponseRecorder { return h.form("") }, http.StatusInternalServerError},
		{"write failure", `workspace="alpha" crate="` + h.crate.ID + `" link="` + h.link.ID + `" outcome=store_failure request_id="`, func() { h.double.recordErr = leak },
			func() *httptest.ResponseRecorder { return h.send(h.link.Value, "", text) }, http.StatusInternalServerError},
		{"inbox limit", `workspace="alpha" crate="` + h.crate.ID + `" link="` + h.link.ID + `" outcome=message_refused_inbox_limit`,
			func() { h.double.recordErr = fmt.Errorf("%w: %s %s", store.ErrReplyMessageLimit, text, h.link.Value) },
			func() *httptest.ResponseRecorder { return h.send(h.link.Value, "", text) }, http.StatusTooManyRequests},
		{"revoked at the write", `workspace="alpha" crate="` + h.crate.ID + `" link="` + h.link.ID + `" outcome=message_refused_link_not_active`,
			func() { h.double.recordErr = fmt.Errorf("%w: %s %s", store.ErrReplyLinkRevoked, text, h.link.Value) },
			func() *httptest.ResponseRecorder { return h.send(h.link.Value, "", text) }, http.StatusNotFound},
	}
	for _, c := range cases {
		// Each case checks only the lines its own request wrote.
		before := len(logs.String())
		c.set()
		response := c.send()
		h.double.digestErr, h.double.crateErr, h.double.recordErr = nil, nil, nil
		requireReplyStatus(t, c.name, response, c.status)
		if c.status == http.StatusInternalServerError && response.Body.String() != "internal server error\n" {
			t.Fatalf("%s: body = %q, want the generic 500", c.name, response.Body)
		}
		if written := logs.String()[before:]; !strings.Contains(written, c.want) {
			t.Fatalf("%s: no line holding %s in this request's output:\n%s", c.name, c.want, written)
		}
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "outcome=store_failure") && (!strings.Contains(line, "failure=store_error") || strings.Contains(line, `request_id=""`)) {
			t.Fatalf("a failure line has no request ID or class: %s", line)
		}
	}

	written := logs.String()
	for _, path := range []string{`"POST http://example.com/v1/reply/form`, `"POST http://example.com/v1/reply/messages`} {
		if !strings.Contains(written, path) {
			t.Fatalf("the access log has no line for %s:\n%s", path, written)
		}
	}
	if !strings.Contains(written, `link="`+h.link.ID+`" outcome=message_stored`) {
		t.Fatalf("no reply-link line for the stored message:\n%s", written)
	}
	for _, secret := range []string{h.link.Value, revoked.Value, "LOGMARK", "backend says", store.ReplyLinkPrefix} {
		if strings.Contains(written, secret) {
			t.Fatalf("a log line holds %q:\n%s", secret, written)
		}
	}
}

// TestFeedbackReplyLinkArrivalTime proves that a message is stored with the
// time it arrived: the clock moves while the body is read and while the link
// is looked up, and the write still gets the time read before both, which
// the served report shows as first_seen and last_seen
// (component-feedback-reports v9 invariant 35).
func TestFeedbackReplyLinkArrivalTime(t *testing.T) {
	t.Parallel()
	h := newReplyPublicHarness(t, 0, roomy)
	arrived := h.clock.Now()
	h.double.afterDigest = func() { h.clock.advance(3 * time.Second) }
	slowBody := func(request *http.Request) {
		body := replyMessageBody(h.link.Value, store.ReplyMessageProblem, "late body")
		request.ContentLength = -1
		request.Body = io.NopCloser(&replyLinkSlowReader{reader: strings.NewReader(body), clock: h.clock})
	}
	requireReplyStatus(t, "message", h.post("/v1/reply/messages", "", "", slowBody), http.StatusAccepted)
	if moved := h.clock.Now().Sub(arrived); moved < 4*time.Second {
		t.Fatalf("the clock moved %s between arrival and write, want at least 4s", moved)
	}
	h.double.mu.Lock()
	received := slices.Clone(h.double.received)
	h.double.mu.Unlock()
	if len(received) != 1 || !received[0].ArrivedAt.Equal(arrived) {
		t.Fatalf("the write got %+v, want the arrival %s", received, arrived)
	}
	stored := h.stored()
	want := store.EnvironmentTime(arrived).Format(time.RFC3339Nano)
	if len(stored) != 1 {
		t.Fatalf("stored %d reports, want 1", len(stored))
	}
	if stored[0]["first_seen"] != want || stored[0]["last_seen"] != want {
		t.Fatalf("stored first_seen=%v last_seen=%v, want %s", stored[0]["first_seen"], stored[0]["last_seen"], want)
	}
}

// replyLinkSlowReader moves the clock by one second on each read, as a slow
// sender would.
type replyLinkSlowReader struct {
	reader io.Reader
	clock  *replyLinkTestClock
}

func (r *replyLinkSlowReader) Read(p []byte) (int, error) {
	r.clock.advance(time.Second)
	if len(p) > 8 {
		p = p[:8]
	}
	return r.reader.Read(p)
}

// TestFeedbackReplyLinkPage proves the page's address: GET /reply and GET
// /reply/ each answer 200 with the dashboard's embedded index.html under
// Cache-Control: no-cache and with no redirect, with a valid dashboard
// session cookie and without one. The recorder follows no redirect
// (component-http-api invariant 37; component-reply-links invariant 14).
func TestFeedbackReplyLinkPage(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	index, err := dashboardAssets.ReadFile("dashboard/index.html")
	if err != nil || len(index) == 0 {
		t.Fatalf("embedded index.html: %d bytes, err=%v", len(index), err)
	}
	for _, path := range []string{"/reply", "/reply/"} {
		for name, prepare := range map[string]func(*http.Request){
			"without a session": func(*http.Request) {},
			"with a session": func(r *http.Request) {
				r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
			},
		} {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			prepare(request)
			response := httptest.NewRecorder()
			h.handler.ServeHTTP(response, request)
			what := "GET " + path + " " + name
			requireReplyStatus(t, what, response, http.StatusOK)
			if !bytes.Equal(response.Body.Bytes(), index) {
				t.Fatalf("%s: body is not the dashboard's index.html:\n%s", what, response.Body)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-cache" {
				t.Fatalf("%s: Cache-Control = %q, want no-cache", what, got)
			}
			if got := response.Header().Get("Location"); got != "" {
				t.Fatalf("%s: Location = %q, want no redirect", what, got)
			}
		}
	}
}
