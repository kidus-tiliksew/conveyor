package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// TestForumCrossWorkspaceIsolation proves that every ID a Forum request
// names, by path or by body, is judged inside the caller's workspace: a
// thread, sub-forum, or link of another workspace is 404 on every path, a
// foreign sub-forum, parent comment, or link target is 422, a foreign claim
// is 403, a foreign filter selects nothing, and the other workspace gains no
// event (component-forum invariant 9 and State and failure;
// req-security-boundaries REQ-1).
func TestForumCrossWorkspaceIsolation(t *testing.T) {
	h := newForumHarness(t)
	const beta = "/v1/workspaces/beta/forum"
	betaSubforum := h.want(http.StatusCreated, h.foreign, http.MethodPost, beta+"/subforums", `{"slug":"beta-only","name":"Beta only"}`)
	betaThread := h.want(http.StatusCreated, h.foreign, http.MethodPost, beta+"/threads", `{"subforum_id":"default-general","title":"Beta secret plans","body":"BETA-CANARY body"}`)
	betaThreadID := betaThread["id"].(string)
	betaComment := h.want(http.StatusCreated, h.foreign, http.MethodPost, beta+"/threads/"+betaThreadID+"/comments", `{"body":"Beta reply"}`)
	betaLink := h.want(http.StatusCreated, h.foreign, http.MethodPost, beta+"/threads/"+betaThreadID+"/links", `{"target_kind":"repo_path","target_ref":"app:beta.md"}`)
	betaOrder := h.claimIn("beta", h.betaUser, "", "beta-session")
	betaEvents := len(h.forumEvents("beta"))

	alphaThread := h.thread(h.operator(), "Alpha", "Alpha body")
	alphaThreadID := alphaThread["id"].(string)
	alphaLink := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+alphaThreadID+"/links", `{"target_kind":"repo_path","target_ref":"app:alpha.md"}`)

	for _, token := range []string{h.operator(), h.companion} {
		h.wantError(http.StatusNotFound, "not_found", token, http.MethodGet, forumBase+"/threads/"+betaThreadID, "")
		h.wantError(http.StatusNotFound, "not_found", token, http.MethodPost, forumBase+"/threads/"+betaThreadID+"/comments", `{"body":"x"}`)
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", token, http.MethodPost, forumBase+"/threads", `{"subforum_id":"`+betaSubforum["id"].(string)+`","title":"t","body":"b"}`)
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", token, http.MethodPost, forumBase+"/threads/"+alphaThreadID+"/comments", `{"body":"x","parent_comment_id":"`+betaComment["id"].(string)+`"}`)
		list := h.want(http.StatusOK, token, http.MethodGet, forumBase+"/threads?q=BETA-CANARY", "")
		if len(list["threads"].([]any)) != 0 {
			t.Fatalf("a foreign thread matched: %v", list)
		}
		if got := h.do(token, http.MethodGet, forumBase+"/threads?subforum_id="+betaSubforum["id"].(string), ""); got.Header().Get("X-Conveyor-Total") != "0" {
			t.Fatalf("a foreign sub-forum filter = %s", got.Body)
		}
	}
	operator := h.operator()
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPatch, forumBase+"/subforums/"+betaSubforum["id"].(string), `{"name":"x"}`)
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPost, forumBase+"/subforums/"+betaSubforum["id"].(string)+"/archive", "")
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPatch, forumBase+"/threads/"+betaThreadID, `{"state":"archived"}`)
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPost, forumBase+"/threads/"+betaThreadID+"/read", "")
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPost, forumBase+"/threads/"+betaThreadID+"/links", `{"target_kind":"repo_path","target_ref":"app:x"}`)
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodDelete, forumBase+"/threads/"+betaThreadID+"/links/"+betaLink["id"].(string), "")
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodDelete, forumBase+"/threads/"+alphaThreadID+"/links/"+betaLink["id"].(string), "")
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPost, forumBase+"/threads/"+betaThreadID+"/graduate/task", `{"repo":"app","idempotency_key":"x"}`)
	h.wantError(http.StatusNotFound, "not_found", operator, http.MethodPost, forumBase+"/threads/"+betaThreadID+"/export-planning", "")
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", operator, http.MethodPost, forumBase+"/threads/"+alphaThreadID+"/links", `{"target_kind":"task","target_ref":"`+betaOrder.TaskID+`"}`)
	h.wantError(http.StatusForbidden, "forbidden", h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads/"+alphaThreadID+"/comments", `{"body":"x","work_order_id":"`+betaOrder.ID+`","session_id":"beta-session"}`)
	// Even the order's own claimant cannot use it from another workspace.
	h.wantError(http.StatusNotFound, "workspace_not_found", h.foreign, http.MethodPost, forumBase+"/threads/"+alphaThreadID+"/comments", `{"body":"x","work_order_id":"`+betaOrder.ID+`","session_id":"beta-session"}`)
	// The alpha link is not reachable from beta either.
	h.wantError(http.StatusNotFound, "not_found", h.foreign, http.MethodDelete, beta+"/threads/"+betaThreadID+"/links/"+alphaLink["id"].(string), "")
	if got := len(h.forumEvents("beta")); got != betaEvents {
		t.Fatalf("beta events %d -> %d", betaEvents, got)
	}
	if got := h.want(http.StatusOK, h.foreign, http.MethodGet, beta+"/threads/"+betaThreadID, ""); got["thread"].(map[string]any)["state"] != "open" {
		t.Fatalf("beta thread changed: %v", got)
	}
}

// TestForumNonAuthority proves that Forum activity reaches no authority
// path: the lineage of a task the Forum links to, before and after posts,
// claim posts, links of every kind, moderation, and export, and again after
// a rebuild, is unchanged and holds no Forum node; the task's events are
// unchanged; and the task's live work-order contract and its refreshed
// context carry no Forum text (req-forum AC-1.1, AC-1.2; component-forum
// invariant 1; DEC-170(1)).
func TestForumNonAuthority(t *testing.T) {
	h := newForumHarness(t)
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	h.server.WorkOrders = &workorder.Service{Store: h.st, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}, nil
	}}
	h.handler = h.server.Handler()
	order := h.claim(h.users[core.WorkspaceRoleOperator], "", "authority-session")
	readLineage := func() string {
		request := httptest.NewRequest(http.MethodGet, "/v1/lineage/task/"+order.TaskID+"?max_depth=4", nil)
		request.Header.Set("Authorization", "Bearer "+h.operator())
		request.Header.Set("X-Workspace-ID", "alpha")
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("lineage = %d %s", response.Code, response.Body)
		}
		return response.Body.String()
	}
	taskEvents := func() int {
		events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), order.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	readContract := func() string {
		ctx := store.WithWorkspace(store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "op", OwnerUserID: h.users[core.WorkspaceRoleOperator], Kind: core.CredentialUser}),
			store.Actor{ID: store.UserActorID(h.users[core.WorkspaceRoleOperator]), Role: core.ActorUser}), "alpha")
		request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
		var parts []string
		for _, tool := range []string{"get_work_order", "refresh_work_order_context"} {
			raw, err := h.server.callMCPTool(request, tool, map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": "authority-session"})
			if err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
			encoded, _ := json.Marshal(raw)
			parts = append(parts, string(encoded))
		}
		return strings.Join(parts, "\n")
	}
	lineageBefore, eventsBefore := readLineage(), taskEvents()
	const canary = "FORUM-AUTHORITY-CANARY"
	thread := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads", forumJSON(t, map[string]any{
		"subforum_id": "default-architecture", "title": canary + " title", "body": canary + " body",
		"links": []map[string]string{{"target_kind": "task", "target_ref": order.TaskID}, {"target_kind": "repo_path", "target_ref": "app:internal/x.go"}},
	}))
	threadID := thread["id"].(string)
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"`+canary+` claim reply","work_order_id":"`+order.ID+`","session_id":"authority-session"}`)
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/threads/"+threadID, `{"state":"resolved","humans_only":true}`)
	link := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/links", `{"target_kind":"repo_path","target_ref":"app:docs/y.md"}`)
	h.want(http.StatusNoContent, h.operator(), http.MethodDelete, forumBase+"/threads/"+threadID+"/links/"+link["id"].(string), "")
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/export-planning", "")

	if after := readLineage(); after != lineageBefore || strings.Contains(after, canary) || strings.Contains(after, threadID) || strings.Contains(strings.ToLower(after), "forum") {
		t.Fatalf("lineage changed:\nbefore %s\nafter  %s", lineageBefore, after)
	}
	if got := taskEvents(); got != eventsBefore {
		t.Fatalf("task events %d -> %d", eventsBefore, got)
	}
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/lineage/rebuild", `{"reason":"forum check","request_id":"forum-rebuild"}`)
	if rebuilt := readLineage(); rebuilt != lineageBefore {
		t.Fatalf("lineage after rebuild:\nbefore %s\nafter  %s", lineageBefore, rebuilt)
	}
	if contract := readContract(); strings.Contains(contract, canary) || strings.Contains(contract, threadID) {
		t.Fatalf("the work-order contract carries Forum text: %s", contract)
	}
}
