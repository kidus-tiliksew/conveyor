package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The routes for people of component-reply-links v1 and the crate read's
// reply_link field (feature-production-feedback-people PE-2;
// req-production-feedback AC-9.1, AC-9.6; req-security-boundaries AC-1.6,
// AC-2.8). The harness is the environment harness: a real server over the
// volatile backend with real personal access tokens for each role.

func replyLinkCrateOf(t *testing.T, h *environmentHarness) store.Crate {
	t.Helper()
	var crate store.Crate
	decodeEnvironmentBody(t, h.want(http.StatusCreated, http.MethodPost, "/v1/crates", `{"name":"Replies"}`), &crate)
	return crate
}

func replyLinkPath(crateID string) string { return "/v1/crates/" + crateID + "/reply-link" }

func createReplyLinkAs(t *testing.T, h *environmentHarness, crateID string) (replyLinkCreatedResponse, *httptest.ResponseRecorder) {
	t.Helper()
	response := h.want(http.StatusCreated, http.MethodPost, replyLinkPath(crateID), "")
	var created replyLinkCreatedResponse
	decodeEnvironmentBody(t, response, &created)
	return created, response
}

// crateReplyLinkField reads the reply_link member of the crate read.
func crateReplyLinkField(t *testing.T, h *environmentHarness, crateID string) json.RawMessage {
	t.Helper()
	var detail map[string]json.RawMessage
	decodeEnvironmentBody(t, h.want(http.StatusOK, http.MethodGet, "/v1/crates/"+crateID, ""), &detail)
	field, ok := detail["reply_link"]
	if !ok {
		t.Fatal("the crate read has no reply_link member")
	}
	return field
}

// mcpCrateReplyLinkField reads the reply_link member of MCP get_crate.
func mcpCrateReplyLinkField(t *testing.T, h *environmentHarness, crateID string) json.RawMessage {
	t.Helper()
	page := readAs(t, h.handler, h.tokens[core.WorkspaceRoleViewer], "get_crate", map[string]any{"workspace_id": "alpha", "crate_id": crateID})
	if len(page.Items) != 1 {
		t.Fatalf("get_crate page = %+v", page)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(page.Items[0], &row); err != nil {
		t.Fatal(err)
	}
	field, ok := row["reply_link"]
	if !ok {
		t.Fatalf("get_crate row has no reply_link: %s", page.Items[0])
	}
	return field
}

func requireReplyLinkMetadata(t *testing.T, what string, raw json.RawMessage, created replyLinkCreatedResponse) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("%s reply_link = %s: %v", what, raw, err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"created_at", "created_by", "id"}) || fields["id"] != created.ID || fields["created_by"] != created.CreatedBy {
		t.Fatalf("%s reply_link = %s, want the id, created_by, and created_at of %s", what, raw, created.ID)
	}
	if strings.Contains(string(raw), created.Value) || strings.Contains(string(raw), store.ReplyLinkPrefix) {
		t.Fatalf("%s reply_link holds the value: %s", what, raw)
	}
}

// TestReplyLinkRoutes proves the two routes and both reads: create answers
// 201 with the value once under no-store, a second create replaces the
// link, revoke answers 204 with and without a link, the crate read and MCP
// get_crate serve null or the metadata, and the crates list carries no
// field.
func TestReplyLinkRoutes(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	logs := captureOAuthLogs(t)
	h.handler = h.server.Handler()
	crate := replyLinkCrateOf(t, h)
	if field := crateReplyLinkField(t, h, crate.ID); string(field) != "null" {
		t.Fatalf("a new crate's reply_link = %s, want null", field)
	}
	if field := mcpCrateReplyLinkField(t, h, crate.ID); string(field) != "null" {
		t.Fatalf("a new crate's MCP reply_link = %s, want null", field)
	}
	first, response := createReplyLinkAs(t, h, crate.ID)
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body map[string]any
	decodeEnvironmentBody(t, response, &body)
	keys := make([]string, 0, len(body))
	for key := range body {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"created_at", "created_by", "id", "value"}) {
		t.Fatalf("create answer keys = %v", keys)
	}
	if !strings.HasPrefix(first.Value, store.ReplyLinkPrefix+first.ID+"_") || !strings.HasPrefix(first.ID, "reply_") || !strings.HasPrefix(first.CreatedBy, "user:") || first.CreatedAt.IsZero() {
		t.Fatalf("created link = %+v", first)
	}
	requireReplyLinkMetadata(t, "crate read", crateReplyLinkField(t, h, crate.ID), first)
	requireReplyLinkMetadata(t, "MCP get_crate", mcpCrateReplyLinkField(t, h, crate.ID), first)
	// The crates list carries no reply_link, on the REST read or over MCP.
	list := h.want(http.StatusOK, http.MethodGet, "/v1/crates", "")
	if strings.Contains(list.Body.String(), "reply_link") || strings.Contains(list.Body.String(), first.ID) {
		t.Fatalf("the crates list carries the reply link: %s", list.Body)
	}
	if page := readAs(t, h.handler, h.manager(), "list_crates", map[string]any{"workspace_id": "alpha"}); len(page.Items) != 1 || strings.Contains(string(page.Items[0]), "reply_link") {
		t.Fatalf("list_crates rows = %+v", page.Items)
	}
	second, _ := createReplyLinkAs(t, h, crate.ID)
	if second.ID == first.ID || second.Value == first.Value {
		t.Fatalf("the second create returned the first link: %+v", second)
	}
	requireReplyLinkMetadata(t, "crate read after a replace", crateReplyLinkField(t, h, crate.ID), second)
	if response := h.want(http.StatusNoContent, http.MethodDelete, replyLinkPath(crate.ID), ""); response.Body.Len() != 0 {
		t.Fatalf("revoke body = %s", response.Body)
	}
	if field := crateReplyLinkField(t, h, crate.ID); string(field) != "null" {
		t.Fatalf("reply_link after revoke = %s, want null", field)
	}
	h.want(http.StatusNoContent, http.MethodDelete, replyLinkPath(crate.ID), "")
	// The value is in no read, event, or log line.
	events, err := h.st.ListEvents(h.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	kinds := []string{}
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "crate.reply_link_") {
			kinds = append(kinds, event.Kind)
		}
		for _, link := range []replyLinkCreatedResponse{first, second} {
			secret := strings.TrimPrefix(link.Value, store.ReplyLinkPrefix+link.ID+"_")
			if strings.Contains(string(event.Payload), link.Value) || strings.Contains(string(event.Payload), secret) {
				t.Fatalf("event %s holds a link value", event.Kind)
			}
		}
	}
	if want := []string{store.CrateReplyLinkCreatedEvent, store.CrateReplyLinkCreatedEvent, store.CrateReplyLinkRevokedEvent}; !slices.Equal(kinds, want) {
		t.Fatalf("reply-link events = %v, want %v", kinds, want)
	}
	text := logs.String()
	if !strings.Contains(text, replyLinkPath(crate.ID)) || !strings.Contains(text, "link=\""+first.ID+"\"") {
		t.Fatalf("the access log and the reply-link lines were not captured: %s", text)
	}
	if strings.Contains(text, first.Value) || strings.Contains(text, second.Value) || strings.Contains(text, store.ReplyLinkPrefix) {
		t.Fatal("a log line holds a link value")
	}
}

// TestReplyLinkRouteRefusals proves each refusal and that it records
// nothing: a closed crate answers 409 crate_closed, a missing or foreign
// crate answers 404 crate_not_found, and a revoke on a closed crate with no
// link answers 204.
func TestReplyLinkRouteRefusals(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	crate := replyLinkCrateOf(t, h)
	h.want(http.StatusOK, http.MethodPatch, "/v1/crates/"+crate.ID, `{"state":"closed"}`)
	closed := h.want(http.StatusConflict, http.MethodPost, replyLinkPath(crate.ID), "")
	if code := crateErrorCode(t, closed.Body.Bytes()); code["error"] != "crate_closed" || code["crate_id"] != crate.ID {
		t.Fatalf("closed crate answer = %s", closed.Body)
	}
	h.want(http.StatusNoContent, http.MethodDelete, replyLinkPath(crate.ID), "")
	var foreign store.Crate
	request := httptest.NewRequest(http.MethodPost, "/v1/crates", strings.NewReader(`{"name":"Theirs"}`))
	request.Header.Set("Authorization", "Bearer "+h.foreign)
	request.Header.Set("X-Workspace-ID", "beta")
	created := h.serve(request)
	if created.Code != http.StatusCreated {
		t.Fatalf("foreign crate status=%d body=%s", created.Code, created.Body)
	}
	decodeEnvironmentBody(t, created, &foreign)
	for _, id := range []string{"crate-000000-000000", foreign.ID} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			response := h.want(http.StatusNotFound, method, replyLinkPath(id), "")
			if code := crateErrorCode(t, response.Body.Bytes()); code["error"] != "crate_not_found" {
				t.Fatalf("%s %s answer = %s", method, id, response.Body)
			}
		}
	}
	events, err := h.st.ListEvents(h.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "crate.reply_link_") {
			t.Fatalf("a refused act recorded %s", event.Kind)
		}
	}
	if active, err := h.st.(store.ReplyLinkStore).ActiveReplyLink(h.betaCtx, foreign.ID); err != nil || active != nil {
		t.Fatalf("the foreign crate's link = %+v err=%v", active, err)
	}
}

// TestReplyLinkRoutesRequireCreateTasks proves the capability check of both
// routes: a viewer and a contributor get the workspace not-found refusal and
// record nothing, and both may read the crate (component-reply-links
// invariants 2 and 4).
func TestReplyLinkRoutesRequireCreateTasks(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	crate := replyLinkCrateOf(t, h)
	created, _ := createReplyLinkAs(t, h, crate.ID)
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleContributor} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			if response := h.do(h.tokens[role], method, replyLinkPath(crate.ID), ""); response.Code != http.StatusNotFound {
				t.Fatalf("%s %s status=%d body=%s, want the workspace not-found refusal", role, method, response.Code, response.Body)
			}
		}
		if response := h.do(h.tokens[role], http.MethodGet, "/v1/crates/"+crate.ID, ""); response.Code != http.StatusOK {
			t.Fatalf("%s crate read status=%d", role, response.Code)
		}
	}
	requireReplyLinkMetadata(t, "crate read after refused acts", crateReplyLinkField(t, h, crate.ID), created)
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		if response := h.do(h.tokens[role], http.MethodPost, replyLinkPath(crate.ID), ""); response.Code != http.StatusCreated {
			t.Fatalf("%s create status=%d body=%s", role, response.Code, response.Body)
		}
	}
}

// TestReplyLinkValueIsNoCredential proves req-security-boundaries AC-1.6 and
// component-reply-links invariant 1: an issued link value, active or
// revoked, is an unknown credential to every credential check, /mcp
// included, as a bearer and as a session cookie, and VerifyCredential
// refuses it. The routes include each claim-bound /v1/work-orders/{id}
// route of the agent-capable class, every verification operation on the
// POST mount and every read operation on the GET mount, and a router walk
// requires that list to name every such route that is mounted
// (component-http-api invariants 4 to 9). No MCP tool creates or revokes a
// link.
func TestReplyLinkValueIsNoCredential(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	crate := replyLinkCrateOf(t, h)
	active, _ := createReplyLinkAs(t, h, crate.ID)
	revoked, _ := createReplyLinkAs(t, h, crate.ID)
	revoked, active = active, revoked
	routes := []struct{ method, path string }{
		{http.MethodGet, "/v1/tasks"}, {http.MethodPost, "/v1/tasks"}, {http.MethodGet, "/v1/me"}, {http.MethodGet, "/v1/workspaces"}, {http.MethodGet, "/v1/tokens"},
		{http.MethodGet, "/v1/crates"}, {http.MethodGet, "/v1/crates/" + crate.ID}, {http.MethodPost, replyLinkPath(crate.ID)}, {http.MethodDelete, replyLinkPath(crate.ID)},
		{http.MethodGet, "/v1/feedback-reports"}, {http.MethodGet, "/v1/workspaces/alpha/changes"}, {http.MethodGet, "/v1/work-orders"},
		{http.MethodPost, environmentSignalPath}, {http.MethodPost, "/v1/feedback/reports"},
		{http.MethodPost, "/mcp"}, {http.MethodGet, "/mcp"},
	}
	// The claim-bound delivery routes that requireMCPAuth mounts under
	// /v1/work-orders/{id}. POST admits every verification operation and
	// GET admits the read operations alone.
	const order = "/v1/work-orders/order-1"
	routes = append(routes,
		struct{ method, path string }{http.MethodGet, order + "/pull-request-template"},
		struct{ method, path string }{http.MethodPost, order + "/submit-for-review"},
		struct{ method, path string }{http.MethodPost, order + "/context-refresh"},
		struct{ method, path string }{http.MethodPost, order + "/usage"},
	)
	for _, operation := range verificationTools {
		routes = append(routes, struct{ method, path string }{http.MethodPost, order + "/verification/" + operation})
		if verificationRead(operation) {
			routes = append(routes, struct{ method, path string }{http.MethodGet, order + "/verification/" + operation})
		}
	}
	claimBound := []string{
		"GET /v1/work-orders/{id}/pull-request-template", "POST /v1/work-orders/{id}/submit-for-review",
		"POST /v1/work-orders/{id}/verdict",
		"POST /v1/work-orders/{id}/context-refresh", "POST /v1/work-orders/{id}/usage",
		"POST /v1/work-orders/{id}/verification/{operation}",
		"GET /v1/work-orders/{id}/verification/{operation}",
	}
	// The workspace-class work-order routes take no claim and are not part
	// of the agent-capable class: the order read and the two recovery acts.
	// The verification permission routes are removed (DEC-175(2)).
	workspaceClass := []string{
		"GET /v1/work-orders/{id}", "POST /v1/work-orders/{id}/recover", "POST /v1/work-orders/{id}/preempt",
	}
	var mounted []string
	if err := chi.Walk(h.handler.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.HasPrefix(route, "/v1/work-orders/{id}") {
			mounted = append(mounted, method+" "+route)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, route := range claimBound {
		if !slices.Contains(mounted, route) {
			t.Fatalf("claim-bound route %s is not mounted: %v", route, mounted)
		}
	}
	for _, route := range mounted {
		if !slices.Contains(claimBound, route) && !slices.Contains(workspaceClass, route) {
			t.Fatalf("mounted work-order route %s is in neither list; add it to the credential routes", route)
		}
	}
	for _, value := range []string{active.Value, revoked.Value} {
		if _, err := h.st.VerifyCredential(h.ctx, value); err == nil {
			t.Fatal("VerifyCredential accepted a reply link value")
		}
		for _, route := range routes {
			for name, prepare := range map[string]func(*http.Request){
				"bearer": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+value) },
				"session cookie": func(r *http.Request) {
					r.Header.Set("X-Conveyor-CSRF", "1")
					r.Header.Set("Origin", oauthTestIssuer)
					r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: value})
				},
			} {
				request := httptest.NewRequest(route.method, route.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
				request.Header.Set("X-Workspace-ID", "alpha")
				prepare(request)
				if response := h.serve(request); response.Code != http.StatusUnauthorized {
					t.Fatalf("%s %s with a link value as %s: status=%d body=%s", route.method, route.path, name, response.Code, response.Body)
				}
			}
		}
	}
	if field := crateReplyLinkField(t, h, crate.ID); !strings.Contains(string(field), active.ID) {
		t.Fatalf("a refused link value changed the link: %s", field)
	}
	response := h.do(h.manager(), http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var envelope struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	decodeEnvironmentBody(t, response, &envelope)
	if len(envelope.Result.Tools) == 0 {
		t.Fatalf("tools/list = %s", response.Body)
	}
	for _, tool := range envelope.Result.Tools {
		if strings.Contains(tool.Name, "reply") {
			t.Fatalf("MCP lists a reply-link tool: %s", tool.Name)
		}
		if tool.Name == "get_crate" && !strings.Contains(tool.Description, "reply_link") {
			t.Fatalf("get_crate description does not name reply_link: %s", tool.Description)
		}
	}
}
