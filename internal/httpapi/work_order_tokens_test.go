package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// issueToken issues a work-order token as personal for order and returns the
// decoded answer.
func (h *forumHarness) issueToken(personal, workspace, orderID, body string) map[string]any {
	h.t.Helper()
	return h.want(http.StatusCreated, personal, http.MethodPost, "/v1/workspaces/"+workspace+"/work-orders/"+orderID+"/tokens", body)
}

// tokenClaimArgs are the claim arguments of a token-held session.
func tokenClaimArgs(order core.WorkOrder, session string) map[string]any {
	return map[string]any{"work_order_id": order.ID, "session_id": session, "client_token": session + "-client", "agent": "worker", "model": "worker-model"}
}

// tokenRequest sends one request with the given headers and no other.
func (h *forumHarness) tokenRequest(method, path, body string, headers map[string][]string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

// TestWorkOrderTokenIssueAndRevoke covers the issue and revoke routes: who may
// issue, the one-time secret, the lifetime bounds, the input refusals, and
// revocation.
// case: AC-6.3
func TestWorkOrderTokenIssueAndRevoke(t *testing.T) {
	logs := captureOAuthLogs(t)
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	order := h.queuedOrder(core.StageImplement, "")
	path := "/v1/workspaces/alpha/work-orders/" + order.ID + "/tokens"

	response := h.do(executor, http.MethodPost, path, `{"ttl_seconds":600}`)
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("issue status=%d cache=%q body=%s", response.Code, response.Header().Get("Cache-Control"), response.Body)
	}
	var issued map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(issued))
	for key := range issued {
		keys = append(keys, key)
	}
	if want := []string{"expires_at", "token", "token_id", "work_order_id", "workspace_id"}; !sameStrings(keys, want) {
		t.Fatalf("issue answer fields=%v, want %v", keys, want)
	}
	secret := issued["token"].(string)
	if !store.WellFormedWorkOrderToken(secret) || issued["workspace_id"] != "alpha" || issued["work_order_id"] != order.ID {
		t.Fatalf("issue answer=%v", issued)
	}
	expires, err := time.Parse(time.RFC3339Nano, issued["expires_at"].(string))
	if err != nil || expires.Before(time.Now().Add(9*time.Minute)) || expires.After(time.Now().Add(11*time.Minute)) {
		t.Fatalf("expires_at=%v err=%v, want about ten minutes ahead", issued["expires_at"], err)
	}
	defaulted := h.issueToken(executor, "alpha", order.ID, "")
	if expires, _ := time.Parse(time.RFC3339Nano, defaulted["expires_at"].(string)); expires.Before(time.Now().Add(29 * time.Minute)) {
		t.Fatalf("an issue without ttl_seconds expires at %v", defaulted["expires_at"])
	}

	// Each refused issue answers without a token.
	for _, refused := range []struct {
		name, token, path, body string
		status                  int
	}{
		{"viewer without claim_work", h.tokens[core.WorkspaceRoleViewer], path, "", http.StatusNotFound},
		{"foreign workspace member", h.foreign, path, "", http.StatusNotFound},
		{"order of another workspace", h.foreign, "/v1/workspaces/beta/work-orders/" + order.ID + "/tokens", "", http.StatusNotFound},
		{"missing order", executor, "/v1/workspaces/alpha/work-orders/missing-order/tokens", "", http.StatusNotFound},
		{"Companion token", h.noGrant, path, "", http.StatusUnauthorized},
		{"work-order token", secret, path, "", http.StatusNotFound},
		{"no credential", "", path, "", http.StatusUnauthorized},
		{"zero lifetime", executor, path, `{"ttl_seconds":0}`, http.StatusBadRequest},
		{"lifetime over an hour", executor, path, `{"ttl_seconds":3601}`, http.StatusBadRequest},
		{"fractional lifetime", executor, path, `{"ttl_seconds":1.5}`, http.StatusBadRequest},
		{"string lifetime", executor, path, `{"ttl_seconds":"60"}`, http.StatusBadRequest},
		{"unknown field", executor, path, `{"ttl_seconds":60,"scope":"all"}`, http.StatusBadRequest},
		{"repeated field", executor, path, `{"ttl_seconds":60,"ttl_seconds":3600}`, http.StatusBadRequest},
		{"oversized body", executor, path, `{"ttl_seconds":60,"pad":"` + strings.Repeat("x", 2048) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		got := h.do(refused.token, http.MethodPost, refused.path, refused.body)
		if got.Code != refused.status || strings.Contains(got.Body.String(), core.WorkOrderTokenPrefix) {
			t.Errorf("%s: status=%d body=%s, want %d without a token", refused.name, got.Code, got.Body, refused.status)
		}
	}

	// Another person's live claim takes no token, and a finished one none.
	claimed := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(h.operator(), "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": claimed.ID, "session_id": "operator-session", "client_token": "operator-client", "agent": "a", "model": "m"})
	if got := h.do(executor, http.MethodPost, "/v1/workspaces/alpha/work-orders/"+claimed.ID+"/tokens", ""); got.Code != http.StatusConflict {
		t.Fatalf("an issue for another person's claim status=%d body=%s", got.Code, got.Body)
	}
	own := h.issueToken(h.operator(), "alpha", claimed.ID, "")
	if own["token"] == "" {
		t.Fatal("the claimant got no token for its live claim")
	}

	// A revocation is exact and repeatable, and the token stops at once.
	if got := h.mcpRaw(secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); got.status != http.StatusOK {
		t.Fatalf("a live token's tools/list status=%d", got.status)
	}
	tokenID := issued["token_id"].(string)
	h.want(http.StatusNotFound, executor, http.MethodDelete, "/v1/workspaces/alpha/work-orders/"+claimed.ID+"/tokens/"+tokenID, "")
	h.want(http.StatusNotFound, h.foreign, http.MethodDelete, "/v1/workspaces/beta/work-orders/"+order.ID+"/tokens/"+tokenID, "")
	h.want(http.StatusNoContent, executor, http.MethodDelete, path+"/"+tokenID, "")
	h.want(http.StatusNoContent, executor, http.MethodDelete, path+"/"+tokenID, "")
	if got := h.mcpRaw(secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); got.status != http.StatusUnauthorized {
		t.Fatalf("a revoked token's tools/list status=%d", got.status)
	}
	h.want(http.StatusNotFound, executor, http.MethodDelete, path+"/wot_missing", "")

	// No route reads a token back, and the secret reaches no log or event.
	if got := h.do(executor, http.MethodGet, path, ""); got.Code == http.StatusOK && strings.Contains(got.Body.String(), secret) {
		t.Fatal("a read returned the token")
	}
	events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(string(event.Payload), core.WorkOrderTokenPrefix) {
			t.Fatalf("event %s holds a token: %s", event.Kind, event.Payload)
		}
	}
	// A token sent in a query or a path is refused and never logged.
	for _, leaked := range []string{"/v1/tasks?token=" + secret, "/v1/tasks/" + secret} {
		if got := h.do(executor, http.MethodGet, leaked, ""); got.Code != http.StatusUnauthorized {
			t.Errorf("GET with a token in the URL status=%d", got.Code)
		}
	}
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), defaulted["token"].(string)) {
		t.Fatal("a log line holds a token secret")
	}
}

// TestWorkOrderTokenScope holds the token to its own order on both
// transports: the calls of its order and stage work, and every other call,
// route, credential mix, or selector is refused without effect. The order's
// end stops the token on a connection that already worked.
// case: AC-6.1
func TestWorkOrderTokenScope(t *testing.T) {
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	order := h.queuedOrder(core.StageImplement, "")
	other := h.queuedOrder(core.StageImplement, "")
	secret := h.issueToken(executor, "alpha", order.ID, "")["token"].(string)

	personalList := h.mcpRaw(executor, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tokenList := h.mcpRaw(secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if tokenList.status != http.StatusOK || tokenList.raw != personalList.raw {
		t.Fatal("a token's tools/list differs from a person's")
	}
	for _, method := range []string{"initialize", "ping"} {
		if got := h.mcpRaw(secret, `{"jsonrpc":"2.0","id":1,"method":"`+method+`"}`); got.status != http.StatusOK || got.rpcError != nil {
			t.Fatalf("%s status=%d raw=%s", method, got.status, got.raw)
		}
	}

	// Before the claim only the claim of its own order works.
	h.mcpRefused(secret, "get_work_order", map[string]any{"work_order_id": order.ID, "session_id": "token-session"}, "work_order_id and session_id of its own order")
	h.mcpRefused(secret, "claim_work_order", tokenClaimArgs(other, "token-session"), "work_order_id and session_id of its own order")
	claimed := h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, "token-session"))
	if claimed["id"] != order.ID || claimed["claimed_by"] != core.TaskRunClaimantID(h.users[core.WorkspaceRoleExecutor]) {
		t.Fatalf("token claim = %v", claimed)
	}
	own := map[string]any{"work_order_id": order.ID, "session_id": "token-session"}
	with := func(extra map[string]any) map[string]any {
		args := map[string]any{}
		for key, value := range own {
			args[key] = value
		}
		for key, value := range extra {
			args[key] = value
		}
		return args
	}
	h.mcpOK(secret, "get_work_order", own)
	h.mcpOK(secret, "get_work_order", with(map[string]any{"workspace_id": "alpha"}))
	h.mcpOK(secret, "report_progress", with(map[string]any{"message": "The worker started, and next it reads the plan."}))
	h.mcpOK(secret, "renew_work_order", with(map[string]any{"lease_seconds": 600}))

	// Every refused call leaves the order as it was.
	before := h.order(order.ID)
	for _, refused := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"list_work_orders", map[string]any{}, "not available to a work-order token"},
		{"list_tasks", map[string]any{}, "not available to a work-order token"},
		{"get_task", map[string]any{"task_id": order.TaskID}, "not available to a work-order token"},
		{"get_board", map[string]any{}, "not available to a work-order token"},
		{"create_task", map[string]any{"title": "x", "body": "x", "repo": "app", "idempotency_key": "k"}, "not available to a work-order token"},
		{"attach_task_branch", map[string]any{"task_id": order.TaskID, "branch": "x"}, "not available to a work-order token"},
		{"add_task_dependency", map[string]any{"task_id": order.TaskID, "depends_on": other.TaskID}, "not available to a work-order token"},
		{"refresh_work_order_context", own, "not available to a work-order token"},
		{"set_assignee", map[string]any{"task_id": order.TaskID}, "not available to a work-order token"},
		{"edit_task", map[string]any{"task_id": order.TaskID, "title": "x"}, "not available to a work-order token"},
		{"put_reference_document", map[string]any{"title": "x", "content": "x"}, "not available to a work-order token"},
		{"set_stage_preference", map[string]any{}, "not available to a work-order token"},
		{"create_forum_thread", with(map[string]any{"subforum_id": "default-general", "title": "x", "body": "x"}), "not available to a work-order token"},
		{"create_interview", map[string]any{}, "not available to a work-order token"},
		{"search_documents", with(map[string]any{"query": "x"}), "not available to a work-order token"},
		{"list_decisions", own, "not available to a work-order token"},
		{"submit_review_summary", own, "not available to a work-order token"},
		{"await_review", own, "not available to a work-order token"},
		{"get_work_order", map[string]any{"work_order_id": other.ID, "session_id": "token-session"}, "its own order"},
		{"get_work_order", map[string]any{"work_order_id": order.ID, "session_id": "another-session"}, "its own order"},
		{"get_work_order", map[string]any{"work_order_id": order.ID}, "session_id of this work-order token's live claim is required"},
		{"get_work_order", with(map[string]any{"workspace_id": "beta"}), "cannot open this workspace"},
		{"report_progress", with(map[string]any{"task_id": other.TaskID, "message": "x"}), "its own order"},
		{"get_decision", with(map[string]any{"decision_id": "DEC-1", "interview_id": "interview-1"}), "its own order"},
		{"get_decision", with(map[string]any{"decision_id": "DEC-1", "include_history": true}), "its own order"},
		{"get_verification_context", with(nil), "does not serve the stage"},
		{"submit_review_verdict", with(map[string]any{"verdict": "approve"}), "does not serve the stage"},
		{"get_decision", with(map[string]any{"decision_id": "DEC-1"}), "only the documents, versions, and decisions that its order pins"},
		{"get_document", with(map[string]any{"kind": "requirement", "document_id": "req-unrelated"}), "only the documents, versions, and decisions that its order pins"},
	} {
		answer := h.mcpCall(secret, refused.name, refused.args)
		if answer.status != http.StatusOK || !answer.isError || !strings.Contains(answer.text, refused.want) {
			t.Errorf("%s %v: status=%d isError=%v text=%q, want refusal %q", refused.name, refused.args, answer.status, answer.isError, answer.text, refused.want)
		}
	}
	if after := h.order(order.ID); after.State != before.State || after.AttemptID != before.AttemptID || after.SessionID != before.SessionID {
		t.Fatalf("a refused call changed the order: %+v", after)
	}

	// The REST boundary: only the claim-bound delivery routes, with the
	// token alone, for its own order.
	bearer := map[string][]string{"Authorization": {"Bearer " + secret}}
	usage := `{"session_id":"token-session","tokens_in":10,"tokens_out":5}`
	if got := h.tokenRequest(http.MethodPost, "/v1/work-orders/"+order.ID+"/usage", usage, bearer); got.Code != http.StatusOK {
		t.Fatalf("token usage report status=%d body=%s", got.Code, got.Body)
	}
	for _, refused := range []struct {
		name, method, path, body string
		headers                  map[string][]string
		status                   int
	}{
		{"task list", http.MethodGet, "/v1/tasks", "", bearer, http.StatusNotFound},
		{"workspace list", http.MethodGet, "/v1/workspaces", "", bearer, http.StatusNotFound},
		{"work-order read", http.MethodGet, "/v1/work-orders/" + order.ID, "", bearer, http.StatusNotFound},
		{"token issue", http.MethodPost, "/v1/workspaces/alpha/work-orders/" + order.ID + "/tokens", "", bearer, http.StatusNotFound},
		{"context refresh", http.MethodPost, "/v1/work-orders/" + order.ID + "/context-refresh", `{"session_id":"token-session"}`, bearer, http.StatusNotFound},
		{"recovery", http.MethodPost, "/v1/work-orders/" + order.ID + "/recover", "", bearer, http.StatusNotFound},
		{"task close", http.MethodPost, "/v1/tasks/" + order.TaskID + "/close", "", bearer, http.StatusNotFound},
		{"user administration", http.MethodPost, "/v1/users", "", bearer, http.StatusNotFound},
		{"dashboard", http.MethodGet, "/", "", bearer, http.StatusNotFound},
		{"GET on /mcp", http.MethodGet, "/mcp", "", bearer, http.StatusMethodNotAllowed},
		{"encoded path", http.MethodPost, "/v1/work-orders/" + order.ID + "%2Fusage", usage, bearer, http.StatusNotFound},
		{"usage with GET", http.MethodGet, "/v1/work-orders/" + order.ID + "/usage", "", bearer, http.StatusNotFound},
		{"another order", http.MethodPost, "/v1/work-orders/" + other.ID + "/usage", usage, bearer, http.StatusNotFound},
		{"another workspace in the body", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", `{"workspace_id":"beta","session_id":"token-session","tokens_in":1,"tokens_out":1}`, bearer, http.StatusNotFound},
		{"another session in the body", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", `{"session_id":"another","tokens_in":1,"tokens_out":1}`, bearer, http.StatusNotFound},
		{"repeated session in the body", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", `{"session_id":"another","session_id":"token-session","tokens_in":1,"tokens_out":1}`, bearer, http.StatusNotFound},
		{"another workspace header", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", usage, map[string][]string{"Authorization": {"Bearer " + secret}, "X-Workspace-Id": {"beta"}}, http.StatusNotFound},
		{"another workspace in the query", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage?workspace_id=beta", usage, bearer, http.StatusNotFound},
		{"beside a session cookie", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", usage, map[string][]string{"Authorization": {"Bearer " + secret}, "Cookie": {dashboardSessionCookie + "=x"}}, http.StatusUnauthorized},
		{"beside a personal token", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", usage, map[string][]string{"Authorization": {"Bearer " + secret, "Bearer " + executor}}, http.StatusUnauthorized},
		{"in another header", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"Bearer " + executor}, "X-Token": {secret}}, http.StatusUnauthorized},
		{"in the query", http.MethodGet, "/v1/tasks?token=" + secret, "", map[string][]string{"Authorization": {"Bearer " + executor}}, http.StatusUnauthorized},
		{"malformed", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", usage, map[string][]string{"Authorization": {"Bearer " + secret + "!"}}, http.StatusUnauthorized},
		{"another scheme", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", usage, map[string][]string{"Authorization": {"Basic " + secret}}, http.StatusUnauthorized},
		{"personal bearer before a short reserved one", http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string][]string{"Authorization": {"Bearer " + executor, "Bearer cwo_x"}}, http.StatusUnauthorized},
		{"short reserved bearer before a personal one", http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string][]string{"Authorization": {"Bearer cwo_x", "Bearer " + executor}}, http.StatusUnauthorized},
		{"short reserved bearer alone", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"Bearer cwo_x"}}, http.StatusUnauthorized},
		{"bare reserved prefix", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"Bearer cwo_"}}, http.StatusUnauthorized},
		{"reserved prefix without a scheme", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"cwo_x"}}, http.StatusUnauthorized},
		{"reserved cookie beside a personal bearer", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"Bearer " + executor}, "Cookie": {"worker=cwo_x"}}, http.StatusUnauthorized},
		{"token and personal bearer in one value", http.MethodGet, "/v1/tasks", "", map[string][]string{"Authorization": {"Bearer " + executor + " cwo_x"}}, http.StatusUnauthorized},
		{"usage without a session", http.MethodPost, "/v1/work-orders/" + order.ID + "/usage", `{"tokens_in":1,"tokens_out":1}`, bearer, http.StatusBadRequest},
		{"verdict on an implementation order", http.MethodPost, "/v1/work-orders/" + order.ID + "/verdict", `{"session_id":"token-session","verdict":"approve"}`, bearer, http.StatusConflict},
	} {
		got := h.tokenRequest(refused.method, refused.path, refused.body, refused.headers)
		if got.Code != refused.status {
			t.Errorf("%s: status=%d body=%s, want %d", refused.name, got.Code, got.Body, refused.status)
		}
	}
	if after := h.order(order.ID); after.State != before.State || after.AttemptID != before.AttemptID {
		t.Fatalf("a refused request changed the order: %+v", after)
	}

	// A person's credential still reaches what it reached before.
	if got := h.do(executor, http.MethodGet, "/v1/tasks?workspace=alpha", ""); got.Code != http.StatusOK {
		t.Fatalf("a person's task list status=%d", got.Code)
	}

	// A release ends the token on both transports, also on the connection
	// that already worked, and a later attempt needs a new token.
	h.mcpOK(secret, "release_work_order", with(map[string]any{"reason": "The worker stopped, and a person takes over."}))
	if got := h.mcpRaw(secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); got.status != http.StatusUnauthorized {
		t.Fatalf("a released order's token tools/list status=%d", got.status)
	}
	if got := h.tokenRequest(http.MethodPost, "/v1/work-orders/"+order.ID+"/usage", usage, bearer); got.Code != http.StatusUnauthorized {
		t.Fatalf("a released order's token usage status=%d body=%s", got.Code, got.Body)
	}
}

// TestWorkOrderTokenEnds proves that a token stops at its next use after each
// way it can end: expiry, revocation, the issuer's deactivation, the loss of
// claim permission, and the order's end.
// case: AC-6.2
func TestWorkOrderTokenEnds(t *testing.T) {
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	ownerCtx := store.WithWorkspace(h.ownerTx, "alpha")
	for _, end := range []struct {
		name string
		run  func(order core.WorkOrder, tokenID, secret string)
	}{
		{"expiry", func(core.WorkOrder, string, string) { time.Sleep(1100 * time.Millisecond) }},
		{"revocation", func(order core.WorkOrder, tokenID, _ string) {
			h.want(http.StatusNoContent, executor, http.MethodDelete, "/v1/workspaces/alpha/work-orders/"+order.ID+"/tokens/"+tokenID, "")
		}},
		{"claim by another session", func(order core.WorkOrder, _, _ string) {
			h.mcpOK(executor, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": "person-session", "client_token": "person-client", "agent": "a", "model": "m"})
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			order := h.queuedOrder(core.StageImplement, "")
			body := ""
			if end.name == "expiry" {
				body = `{"ttl_seconds":1}`
			}
			issued := h.issueToken(executor, "alpha", order.ID, body)
			secret := issued["token"].(string)
			if got := h.mcpRaw(secret, list); got.status != http.StatusOK {
				t.Fatalf("a live token status=%d", got.status)
			}
			end.run(order, issued["token_id"].(string), secret)
			if got := h.mcpRaw(secret, list); got.status != http.StatusUnauthorized {
				t.Fatalf("after %s the token status=%d", end.name, got.status)
			}
		})
	}

	// Losing claim_work stops the token at once, and the issuer's
	// deactivation ends it for good.
	_, memberPAT := h.member("token-issuer@example.test", "Token issuer", "alpha", core.WorkspaceRoleExecutor)
	order := h.queuedOrder(core.StageImplement, "")
	secret := h.issueToken(memberPAT, "alpha", order.ID, "")["token"].(string)
	if _, err := h.st.GrantWorkspaceRole(ownerCtx, "token-issuer@example.test", "alpha", core.WorkspaceRoleViewer); err != nil {
		t.Fatal(err)
	}
	if got := h.mcpRaw(secret, list); got.status != http.StatusUnauthorized {
		t.Fatalf("a token of an issuer without claim_work status=%d", got.status)
	}
	if _, err := h.st.GrantWorkspaceRole(ownerCtx, "token-issuer@example.test", "alpha", core.WorkspaceRoleExecutor); err != nil {
		t.Fatal(err)
	}
	if got := h.mcpRaw(secret, list); got.status != http.StatusOK {
		t.Fatalf("a token after the issuer's role came back status=%d", got.status)
	}
	if _, err := h.st.DeactivateAccount(h.ownerTx, "token-issuer@example.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.ReactivateAccount(h.ownerTx, "token-issuer@example.test"); err != nil {
		t.Fatal(err)
	}
	if got := h.mcpRaw(secret, list); got.status != http.StatusUnauthorized {
		t.Fatalf("a token after the issuer's deactivation status=%d", got.status)
	}
}

// TestWorkOrderTokenPolicyIsClosed holds the token's tool list to the
// published inventory: every listed call is a real tool or the template
// route, and a tool outside the list, a new tool included, is refused.
func TestWorkOrderTokenPolicyIsClosed(t *testing.T) {
	listed := map[string]bool{}
	for _, tool := range mcpTools() {
		listed[tool["name"].(string)] = true
	}
	var admitted []string
	for name := range workOrderTokenTools {
		if name != workOrderTokenTemplateCall && !listed[name] {
			t.Errorf("the token policy admits %q, which is no tool", name)
		}
		admitted = append(admitted, name)
	}
	for _, refused := range []string{"list_work_orders", "create_task", "edit_task", "attach_plan", "put_reference_document", "refresh_work_order_context", "await_review", "submit_review_summary", "get_task_status", "list_documents", "search_documents", "list_decisions", "set_stage_preference", "propose_environment_change", "future_tool"} {
		if _, ok := workOrderTokenTools[refused]; ok {
			t.Errorf("the token policy admits %q", refused)
		}
	}
	if len(admitted) != 31 {
		t.Errorf("the token policy admits %d calls, want 31: %v", len(admitted), admitted)
	}
	if !reflect.DeepEqual(workOrderTokenRESTActions, map[string]string{"pull-request-template": http.MethodGet, "submit-for-review": http.MethodPost, "verdict": http.MethodPost, "usage": http.MethodPost}) {
		t.Errorf("the token REST actions changed: %v", workOrderTokenRESTActions)
	}
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	seen := map[string]int{}
	for _, value := range got {
		seen[value]++
	}
	for _, value := range want {
		if seen[value] == 0 {
			return false
		}
		seen[value]--
	}
	return true
}

// pinnedOrderStore gives one order the governance pin and served
// requirements that a claim would have pinned, so the read rule can be
// tested without a whole corpus.
type pinnedOrderStore struct {
	store.Store
	orderID      string
	pin          *core.GovernanceSnapshot
	requirements []core.ServedRequirementContext
}

func (p pinnedOrderStore) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := p.Store.GetWorkOrder(ctx, id)
	if err == nil && id == p.orderID {
		order.GovernanceSnapshot, order.ServedRequirementSnapshot = p.pin, p.requirements
	}
	return order, err
}

// TestWorkOrderTokenReadsOnlyPinnedAuthority holds a token's document and
// decision reads to what its order pins: pinned decisions and pinned
// versions work for whole, outline, and section reads, an omitted version
// reads the pinned one even when a newer one is current, and every other
// document, version, decision, or reference document is refused before the
// read.
// case: AC-6.1
func TestWorkOrderTokenReadsOnlyPinnedAuthority(t *testing.T) {
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	// A review order reads what its claim pinned.
	order := h.queuedOrder(core.StageReview, "")
	secret := h.issueToken(executor, "alpha", order.ID, "")["token"].(string)
	h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, "read-session"))
	h.server.Store = pinnedOrderStore{Store: h.st, orderID: order.ID,
		pin:          &core.GovernanceSnapshot{Decisions: []core.Decision{{ID: "DEC-7"}}, Designs: []core.GovernanceDesignContext{{ID: "design-pinned", Version: 3}}},
		requirements: []core.ServedRequirementContext{{ID: "req-pinned", Version: 2}}}
	ctx, err := h.server.authenticateWorkOrderToken(t.Context(), secret)
	if err != nil {
		t.Fatal(err)
	}
	own := func(extra map[string]any) map[string]any {
		args := map[string]any{"work_order_id": order.ID, "session_id": "read-session"}
		for key, value := range extra {
			args[key] = value
		}
		return args
	}
	for _, read := range []struct {
		name, tool string
		args       map[string]any
		admitted   bool
		version    int
	}{
		{"pinned decision", "get_decision", own(map[string]any{"decision_id": "DEC-7"}), true, 0},
		{"unrelated active decision", "get_decision", own(map[string]any{"decision_id": "DEC-8"}), false, 0},
		{"pinned requirement, whole, version omitted", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-pinned"}), true, 2},
		{"pinned requirement, outline", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-pinned", "outline": true}), true, 2},
		{"pinned requirement, section at its version", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-pinned", "section_id": "s1", "version": float64(2)}), true, 2},
		{"pinned requirement, a newer version", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-pinned", "version": float64(3)}), false, 0},
		{"pinned requirement, local ID", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-pinned", "local_id": "REQ-1"}), true, 2},
		{"pinned design, section", "get_document", own(map[string]any{"kind": "system_design", "document_id": "design-pinned", "section_id": "rules"}), true, 3},
		{"pinned design, an older version", "get_document", own(map[string]any{"kind": "system_design", "document_id": "design-pinned", "version": float64(2)}), false, 0},
		{"unrelated requirement", "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-other"}), false, 0},
		{"design ID read as a requirement", "get_document", own(map[string]any{"kind": "requirement", "document_id": "design-pinned"}), false, 0},
		{"reference document", "get_document", own(map[string]any{"kind": "reference", "document_id": "ref-any"}), false, 0},
	} {
		err := h.server.admitWorkOrderTokenRead(ctx, read.tool, read.args)
		if read.admitted != (err == nil) || (!read.admitted && !errors.Is(err, errWorkOrderTokenRead)) {
			t.Errorf("%s: admission error %v, want admitted=%v", read.name, err, read.admitted)
			continue
		}
		if read.version > 0 {
			if version, _ := readInteger(read.args, "version"); version != read.version || read.args["include_archived"] != true {
				t.Errorf("%s: reads version %d archived=%v, want the pinned %d with archived lookup", read.name, version, read.args["include_archived"], read.version)
			}
		}
		if read.tool == "get_decision" && read.admitted && read.args["include_history"] != true {
			t.Errorf("%s: a pinned decision is not read with its history", read.name)
		}
	}
	// Over /mcp an unpinned read is refused in band and reads nothing.
	h.mcpRefused(secret, "get_decision", own(map[string]any{"decision_id": "DEC-8"}), "only the documents, versions, and decisions that its order pins")
}

// TestWorkOrderTokenCallsByStage holds each call to the order stages it
// serves. The expected table is written by hand, so a policy change that
// opens a call to another stage fails here.
func TestWorkOrderTokenCallsByStage(t *testing.T) {
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	everyStage := "claim_work_order renew_work_order release_work_order get_work_order read_artifact report_progress report_usage upload_transcript get_document get_decision"
	allowed := map[core.Stage]string{
		core.StageImplement: everyStage + " upload_implementer_evidence request_plan_revision submit_for_review pull_request_template",
		core.StageReview:    everyStage + " read_review_material submit_review_verdict get_verification_context get_verification_publication read_verification_evidence get_evidence_schemas",
		core.StageVerify: everyStage + " prepare_verification_operation reconcile_verification_operation submit_verification prepare_verification get_verification_context get_verification_publication" +
			" register_verification_obligation start_verification_attempt report_verification_outcome submit_verification_evidence upload_verification_artifact read_verification_evidence get_evidence_schemas",
		core.StageSpec: everyStage + " submit_plan",
	}
	for _, stage := range []core.Stage{core.StageImplement, core.StageReview, core.StageVerify, core.StageSpec} {
		order := h.queuedOrder(stage, "")
		secret := h.issueToken(executor, "alpha", order.ID, "")["token"].(string)
		session := "stage-" + string(stage)
		h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, session))
		ctx, err := h.server.authenticateWorkOrderToken(t.Context(), secret)
		if err != nil {
			t.Fatal(err)
		}
		open := map[string]bool{}
		for _, name := range strings.Fields(allowed[stage]) {
			open[name] = true
		}
		for name, rule := range workOrderTokenTools {
			_, err := h.server.admitWorkOrderTokenCall(ctx, name, map[string]any{"work_order_id": order.ID, "session_id": session})
			switch {
			case rule.read:
				// Reads pass admission here and meet the pin rule next.
				if err != nil {
					t.Errorf("%s order: %s refused with %v", stage, name, err)
				}
			case open[name] && err != nil:
				t.Errorf("%s order: %s refused with %v", stage, name, err)
			case !open[name] && !errors.Is(err, errWorkOrderTokenStage):
				t.Errorf("%s order: %s answered %v, want the stage refusal", stage, name, err)
			}
		}
	}
}

// TestWorkOrderTokenEndsOnBothTransports proves that each way a token can end
// stops it at its next use on /mcp and on a REST delivery route, over one
// kept-alive connection that worked before the end, and that a later attempt
// of the same order never revives it.
// case: AC-6.2
func TestWorkOrderTokenEndsOnBothTransports(t *testing.T) {
	h := newMCPForumHarness(t)
	server := httptest.NewServer(h.handler)
	t.Cleanup(server.Close)
	client := server.Client()
	executor := h.tokens[core.WorkspaceRoleExecutor]
	ownerCtx := store.WithWorkspace(h.ownerTx, "alpha")
	send := func(secret, method, path, body string) (int, bool) {
		t.Helper()
		reused := false
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		request, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+secret)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return response.StatusCode, reused
	}
	both := func(secret string, order core.WorkOrder, session string) (int, int, bool) {
		t.Helper()
		mcp, _ := send(secret, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		rest, reused := send(secret, http.MethodPost, "/v1/work-orders/"+order.ID+"/usage", `{"session_id":"`+session+`","tokens_in":1,"tokens_out":1}`)
		return mcp, rest, reused
	}
	sequence := 0
	for _, end := range []struct {
		name string
		run  func(order core.WorkOrder, tokenID, session string)
	}{
		{"expiry", func(core.WorkOrder, string, string) { time.Sleep(2100 * time.Millisecond) }},
		{"revocation", func(order core.WorkOrder, tokenID, _ string) {
			h.want(http.StatusNoContent, executor, http.MethodDelete, "/v1/workspaces/alpha/work-orders/"+order.ID+"/tokens/"+tokenID, "")
		}},
		{"loss of claim_work", func(core.WorkOrder, string, string) {
			if _, err := h.st.GrantWorkspaceRole(ownerCtx, "executor@example.test", "alpha", core.WorkspaceRoleViewer); err != nil {
				t.Fatal(err)
			}
		}},
		{"task close", func(order core.WorkOrder, _, _ string) {
			if _, err := taskops.New(h.st).Perform(ownerCtx, order.TaskID, taskops.Command{Kind: core.TaskCancel}); err != nil {
				t.Fatal(err)
			}
		}},
		{"release and a later attempt", func(order core.WorkOrder, _, session string) {
			if _, err := storetest.ReleaseWorkerClaim(ownerCtx, h.st, order.ID, "", core.WorkOrderRelease{SessionID: session, Reason: "The worker stopped.", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}); err != nil {
				t.Fatal(err)
			}
			recovered, err := storetest.RecoverWorkOrder(ownerCtx, h.st, order.ID, "token-later-attempt", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			h.mcpOK(h.operator(), "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": recovered.ID, "session_id": session, "client_token": "later-client", "agent": "a", "model": "m"})
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			if end.name == "loss of claim_work" {
				// The role change below applies to the executor, so the role
				// is restored before each later case.
				defer func() {
					_, _ = h.st.GrantWorkspaceRole(ownerCtx, "executor@example.test", "alpha", core.WorkspaceRoleExecutor)
				}()
			}
			sequence++
			order := h.queuedOrder(core.StageImplement, "")
			body := ""
			if end.name == "expiry" {
				body = `{"ttl_seconds":2}`
			}
			issued := h.issueToken(executor, "alpha", order.ID, body)
			secret := issued["token"].(string)
			session := fmt.Sprintf("ends-%d", sequence)
			h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, session))
			if mcp, rest, _ := both(secret, order, session); mcp != http.StatusOK || rest != http.StatusOK {
				t.Fatalf("a live token answered /mcp %d and REST %d", mcp, rest)
			}
			end.run(order, issued["token_id"].(string), session)
			mcp, rest, reused := both(secret, order, session)
			if mcp != http.StatusUnauthorized || rest != http.StatusUnauthorized {
				t.Fatalf("after %s the token answered /mcp %d and REST %d, want 401 on both", end.name, mcp, rest)
			}
			if !reused {
				t.Fatalf("after %s the refused request did not reuse the kept-alive connection", end.name)
			}
		})
	}
	t.Run("issuer deactivation", func(t *testing.T) {
		_, issuerPAT := h.member("token-ends-issuer@example.test", "Token issuer", "alpha", core.WorkspaceRoleExecutor)
		order := h.queuedOrder(core.StageImplement, "")
		secret := h.issueToken(issuerPAT, "alpha", order.ID, "")["token"].(string)
		h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, "ends-deactivation"))
		if mcp, rest, _ := both(secret, order, "ends-deactivation"); mcp != http.StatusOK || rest != http.StatusOK {
			t.Fatalf("a live token answered /mcp %d and REST %d", mcp, rest)
		}
		if _, err := h.st.DeactivateAccount(h.ownerTx, "token-ends-issuer@example.test"); err != nil {
			t.Fatal(err)
		}
		if mcp, rest, reused := both(secret, order, "ends-deactivation"); mcp != http.StatusUnauthorized || rest != http.StatusUnauthorized || !reused {
			t.Fatalf("after deactivation the token answered /mcp %d and REST %d, reused=%v", mcp, rest, reused)
		}
	})
}

// TestWorkOrderTokenReadsImplementDelivery reads through a real implement
// claim with no store stand-in: the task's served requirement reads at its
// current version, a version the order was not delivered and an unrelated
// requirement are refused, and a decision the claim did not list is refused.
// case: AC-6.1
func TestWorkOrderTokenReadsImplementDelivery(t *testing.T) {
	h := newMCPForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	order := h.queuedOrder(core.StageImplement, "")
	ctx := store.WithWorkspace(h.system, "alpha")
	statement := core.RequirementStatement{ID: "REQ-1", Statement: "A worker shall read its delivered requirement.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "When a worker reads the requirement, the system shall return it."}}}
	content := "# Token reads\n\n```conveyor:requirements\n- id: REQ-1\n  statement: " + statement.Statement + "\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: " + statement.AcceptanceCriteria[0].Statement + "\n```"
	served := func(id string) {
		requirement, version, err := h.st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{Content: content, Statements: []core.RequirementStatement{statement}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = h.st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	served("req-token-served")
	served("req-token-other")
	if _, err := h.st.UpdateTaskContext(ctx, order.TaskID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{"req-token-served"}}}); err != nil {
		t.Fatal(err)
	}
	secret := h.issueToken(executor, "alpha", order.ID, "")["token"].(string)
	h.mcpOK(secret, "claim_work_order", tokenClaimArgs(order, "implement-read"))
	own := func(extra map[string]any) map[string]any {
		args := map[string]any{"work_order_id": order.ID, "session_id": "implement-read"}
		for key, value := range extra {
			args[key] = value
		}
		return args
	}
	read := h.mcpOK(secret, "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-token-served"}))
	items, _ := read["items"].([]any)
	if len(items) != 1 || fmt.Sprint(items[0].(map[string]any)["version"]) != "1" {
		t.Fatalf("the served requirement read %v, want version 1", items)
	}
	h.mcpOK(secret, "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-token-served", "outline": true}))
	const refused = "only the documents, versions, and decisions that its order pins"
	h.mcpRefused(secret, "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-token-served", "version": 2}), refused)
	h.mcpRefused(secret, "get_document", own(map[string]any{"kind": "requirement", "document_id": "req-token-other"}), refused)
	h.mcpRefused(secret, "get_decision", own(map[string]any{"decision_id": "DEC-1"}), refused)
	// A person's read of the unrelated requirement still works.
	h.mcpOK(executor, "get_document", map[string]any{"workspace_id": "alpha", "kind": "requirement", "document_id": "req-token-other"})
}
