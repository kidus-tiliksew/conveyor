package httpapi

// The Forum thread subscription routes and the thread detail's
// subscription_state (component-operator-notifications v5, Public surfaces,
// invariants 11 and 18, State and failure; component-forum v2, Public
// surfaces; component-http-api v96 invariants 4, 9, 10, 16, and 17;
// req-operator-notifications AC-6.1). Each refusal is checked in the plan's
// order, and every bound at the limit, one under, and one over.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func forumSubscriptionPath(workspace, threadID string) string {
	return "/v1/workspaces/" + workspace + "/forum/threads/" + threadID + "/subscription"
}

// subscriptionRow reads a person's stored row directly.
func (h *forumHarness) subscriptionRow(threadID, userID string) (store.ForumThreadSubscription, bool) {
	h.t.Helper()
	row, held, err := h.st.GetForumThreadSubscription(h.system, "alpha", threadID, userID)
	if err != nil {
		h.t.Fatal("read the stored subscription failed")
	}
	return row, held
}

// session signs the user in through a sign-in link and returns the
// dashboard session cookie value.
func (h *forumHarness) session(email string) string {
	h.t.Helper()
	link, err := h.st.IssueSignInLink(h.system, email)
	if err != nil {
		h.t.Fatal("issue sign-in link failed")
	}
	session, _, err := h.st.RedeemSignInLink(h.system, link.Value)
	if err != nil {
		h.t.Fatal("redeem sign-in link failed")
	}
	return session.Value
}

func (h *forumHarness) doSession(session, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	for key, value := range header {
		request.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

func TestForumSubscriptionRoutes(t *testing.T) {
	h := newForumHarness(t)
	viewer, executor := h.tokens[core.WorkspaceRoleViewer], h.tokens[core.WorkspaceRoleExecutor]
	thread := h.thread(executor, "Release plan", "A body")
	threadID := thread["id"].(string)
	path := forumSubscriptionPath("alpha", threadID)

	// No row reads unsubscribed and writes nothing.
	got := h.want(http.StatusOK, viewer, http.MethodGet, path, "")
	if got["thread_id"] != threadID || got["state"] != "unsubscribed" || len(got) != 2 {
		t.Fatalf("first read = %v", got)
	}
	if _, held := h.subscriptionRow(threadID, h.users[core.WorkspaceRoleViewer]); held {
		t.Fatal("a read wrote a row")
	}

	// A PUT records the caller's own state and answers it; a repeat keeps
	// one row; another person's state is unchanged.
	for _, state := range []string{"subscribed", "subscribed", "unsubscribed", "subscribed"} {
		response := h.do(viewer, http.MethodPut, path, `{"state":"`+state+`"}`)
		var body map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		if response.Code != http.StatusOK || body["state"] != state || body["thread_id"] != threadID || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("put %s: status=%d body=%v", state, response.Code, body)
		}
		if row, held := h.subscriptionRow(threadID, h.users[core.WorkspaceRoleViewer]); !held || row.State != state {
			t.Fatalf("put %s: stored row held=%t", state, held)
		}
	}
	if rows, err := h.st.ListForumThreadSubscriptions(h.system, "alpha", threadID); err != nil || len(rows) != 1 {
		t.Fatalf("rows after repeats: %d", len(rows))
	}
	if got := h.want(http.StatusOK, executor, http.MethodGet, path, ""); got["state"] != "unsubscribed" {
		t.Fatalf("another person reads %v", got["state"])
	}

	// The thread detail serves the same state for a person and none for a
	// Companion.
	detail := h.want(http.StatusOK, viewer, http.MethodGet, forumBase+"/threads/"+threadID, "")
	if detail["subscription_state"] != "subscribed" || detail["thread"] == nil || detail["links"] == nil || detail["comments"] == nil || len(detail) != 4 {
		t.Fatalf("person detail = %v", detail)
	}
	if executorDetail := h.want(http.StatusOK, executor, http.MethodGet, forumBase+"/threads/"+threadID, ""); executorDetail["subscription_state"] != "unsubscribed" {
		t.Fatalf("executor detail state = %v", executorDetail["subscription_state"])
	}
	companionDetail := h.want(http.StatusOK, h.companion, http.MethodGet, forumBase+"/threads/"+threadID, "")
	if _, held := companionDetail["subscription_state"]; held || len(companionDetail) != 3 {
		t.Fatalf("Companion detail keys = %d", len(companionDetail))
	}

	// Both routes work on a thread in every state.
	maintainer := h.tokens[core.WorkspaceRoleMaintainer]
	for _, state := range []string{"resolved", "archived", "open"} {
		h.want(http.StatusOK, maintainer, http.MethodPatch, forumBase+"/threads/"+threadID, `{"state":"`+state+`"}`)
		if got := h.want(http.StatusOK, viewer, http.MethodPut, path, `{"state":"unsubscribed"}`); got["state"] != "unsubscribed" {
			t.Fatalf("put on a %s thread = %v", state, got)
		}
		if got := h.want(http.StatusOK, viewer, http.MethodGet, path, ""); got["state"] != "unsubscribed" {
			t.Fatalf("get on a %s thread = %v", state, got)
		}
		if got := h.want(http.StatusOK, viewer, http.MethodGet, forumBase+"/threads/"+threadID, ""); got["subscription_state"] != "unsubscribed" {
			t.Fatalf("detail on a %s thread = %v", state, got["subscription_state"])
		}
	}

	// The server has no mail sender, and both routes still work.
	if h.server.MailConfigured() {
		t.Fatal("the harness unexpectedly configures mail")
	}
}

// TestForumSubscriptionRefusals walks the plan's refusal tables in order.
func TestForumSubscriptionRefusals(t *testing.T) {
	h := newForumHarness(t)
	viewer := h.tokens[core.WorkspaceRoleViewer]
	threadID := h.thread(h.tokens[core.WorkspaceRoleExecutor], "Refusals", "A body")["id"].(string)
	path := forumSubscriptionPath("alpha", threadID)
	betaThread := func() string {
		payload := `{"subforum_id":"default-general","title":"Beta","body":"x"}`
		return h.want(http.StatusCreated, h.foreign, http.MethodPost, "/v1/workspaces/beta/forum/threads", payload)["id"].(string)
	}()

	// Admission: no credential, a Companion token, and a token of another
	// workspace's person.
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		body := `{"state":"subscribed"}`
		if response := h.do("", method, path, body); response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s without a credential: %d", method, response.Code)
		}
		if response := h.do(h.companion, method, path, body); response.Code != http.StatusUnauthorized {
			t.Fatalf("%s with a Companion token: %d", method, response.Code)
		}
		h.wantError(http.StatusNotFound, "workspace_not_found", h.foreign, method, path, body)
		h.wantError(http.StatusBadRequest, "workspace_conflict", viewer, method, path+"?workspace_id=beta", body)
	}

	// Missing, foreign, and long thread IDs name no row: 404, never 422.
	for _, id := range map[string]string{
		"missing":            "fth_missing",
		"another workspace":  betaThread,
		"128 bytes":          strings.Repeat("t", 128),
		"127 bytes":          strings.Repeat("t", 127),
		"129 bytes":          strings.Repeat("t", 129),
		"escaped path slash": "a%2Fb",
	} {
		h.wantError(http.StatusNotFound, "not_found", viewer, http.MethodGet, forumSubscriptionPath("alpha", id), "")
		h.wantError(http.StatusNotFound, "not_found", viewer, http.MethodPut, forumSubscriptionPath("alpha", id), `{"state":"subscribed"}`)
	}
	// The foreign workspace's own thread is still readable there.
	h.want(http.StatusOK, h.foreign, http.MethodGet, forumSubscriptionPath("beta", betaThread), "")

	// Body refusals come before the thread lookup: each answers 422 with
	// its field on a real and on a missing thread, and writes nothing.
	for _, c := range []struct{ label, body, field string }{
		{"empty body", ``, "body"},
		{"not JSON", `{"state":`, "body"},
		{"a list", `["subscribed"]`, "body"},
		{"null body", `null`, "body"},
		{"trailing data", `{"state":"subscribed"} {}`, "body"},
		{"missing state", `{}`, "state"},
		{"null state", `{"state":null}`, "state"},
		{"numeric state", `{"state":1}`, "state"},
		{"unknown state", `{"state":"muted"}`, "state"},
		{"upper-case state", `{"state":"Subscribed"}`, "state"},
		{"repeated state", `{"state":"subscribed","state":"unsubscribed"}`, "state"},
		{"extra field", `{"state":"subscribed","user_id":"someone"}`, "user_id"},
	} {
		for _, target := range []string{path, forumSubscriptionPath("alpha", "fth_missing")} {
			got := h.wantError(http.StatusUnprocessableEntity, "validation_failed", viewer, http.MethodPut, target, c.body)
			fields, _ := got["fields"].([]any)
			if got["message"] == nil || len(fields) != 1 || fields[0].(map[string]any)["field"] != c.field {
				t.Fatalf("%s: refusal = %v", c.label, got)
			}
		}
	}
	if _, held := h.subscriptionRow(threadID, h.users[core.WorkspaceRoleViewer]); held {
		t.Fatal("a refused body wrote a row")
	}

	// The 64 KiB bound: exactly the limit and one under save, one over
	// answers 413 before the thread is read.
	const limit = maxForumSubscriptionBody
	padded := func(size int) string {
		base := `{"state":"subscribed"}`
		return base + strings.Repeat(" ", size-len(base))
	}
	for _, size := range []int{limit, limit - 1} {
		if got := h.want(http.StatusOK, viewer, http.MethodPut, path, padded(size)); got["state"] != "subscribed" {
			t.Fatalf("a %d-byte body = %v", size, got)
		}
	}
	h.wantError(http.StatusRequestEntityTooLarge, "body_too_large", viewer, http.MethodPut, path, padded(limit+1))
	h.wantError(http.StatusRequestEntityTooLarge, "body_too_large", viewer, http.MethodPut, forumSubscriptionPath("alpha", "fth_missing"), padded(limit+1))

	// A dashboard session PUT needs its mutation proof and origin; a GET
	// does not.
	session := h.session("viewer@example.test")
	if response := h.doSession(session, http.MethodGet, path, "", nil); response.Code != http.StatusOK {
		t.Fatalf("session GET: %d", response.Code)
	}
	if response := h.doSession(session, http.MethodPut, path, `{"state":"unsubscribed"}`, nil); response.Code != http.StatusForbidden {
		t.Fatalf("session PUT without proof: %d", response.Code)
	}
	if response := h.doSession(session, http.MethodPut, path, `{"state":"unsubscribed"}`, map[string]string{"X-Conveyor-CSRF": "1", "Origin": "https://attacker.example"}); response.Code != http.StatusForbidden {
		t.Fatalf("session PUT from a foreign origin: %d", response.Code)
	}
	if row, _ := h.subscriptionRow(threadID, h.users[core.WorkspaceRoleViewer]); row.State != "subscribed" {
		t.Fatal("a refused session write changed the row")
	}
	if response := h.doSession(session, http.MethodPut, path, `{"state":"unsubscribed"}`, map[string]string{"X-Conveyor-CSRF": "1", "Origin": oauthTestIssuer}); response.Code != http.StatusOK {
		t.Fatalf("session PUT with proof: %d %s", response.Code, response.Body)
	}
}

// failingForumSubscriptions fails every read and write with a store error
// that holds a secret-looking value.
type failingForumSubscriptions struct{}

var errForumSubscriptionStore = errors.New("pq: connection refused to secret-host")

func (failingForumSubscriptions) GetForumThreadSubscription(context.Context, string, string, string) (store.ForumThreadSubscription, bool, error) {
	return store.ForumThreadSubscription{}, false, errForumSubscriptionStore
}

func (failingForumSubscriptions) ListForumThreadSubscriptions(context.Context, string, string) ([]store.ForumThreadSubscription, error) {
	return nil, errForumSubscriptionStore
}

func (failingForumSubscriptions) SetForumThreadSubscription(context.Context, string, string, string, string, time.Time) (store.ForumThreadSubscription, error) {
	return store.ForumThreadSubscription{}, errForumSubscriptionStore
}

func (failingForumSubscriptions) EnsureForumThreadSubscription(context.Context, string, string, string, time.Time) error {
	return errForumSubscriptionStore
}

// TestForumSubscriptionStoreFailures proves the generic 500 with no cause in
// the body for each route and for a person's thread detail, and that a
// Companion's detail reads no subscription (DEC-105(1)).
func TestForumSubscriptionStoreFailures(t *testing.T) {
	h := newForumHarness(t)
	viewer := h.tokens[core.WorkspaceRoleViewer]
	threadID := h.thread(h.tokens[core.WorkspaceRoleExecutor], "Failures", "A body")["id"].(string)
	h.server.ForumSubscriptions = failingForumSubscriptions{}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, forumSubscriptionPath("alpha", threadID), ""},
		{http.MethodPut, forumSubscriptionPath("alpha", threadID), `{"state":"subscribed"}`},
		{http.MethodGet, forumBase + "/threads/" + threadID, ""},
	} {
		response := h.do(viewer, c.method, c.path, c.body)
		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "secret-host") || !strings.Contains(response.Body.String(), "internal_error") {
			t.Fatalf("%s %s: status=%d", c.method, c.path, response.Code)
		}
	}
	// A refused body still answers 422 before any store read.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", viewer, http.MethodPut, forumSubscriptionPath("alpha", threadID), `{"state":"muted"}`)
	h.want(http.StatusOK, h.companion, http.MethodGet, forumBase+"/threads/"+threadID, "")
}
