package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// decisionModeHarness drives the routes through the whole server with real
// credentials, over one workspace with a crate and its member task.
type decisionModeHarness struct {
	*environmentHarness
	workspace, crate, task string
}

func newDecisionModeHarness(t *testing.T) *decisionModeHarness {
	t.Helper()
	h := &decisionModeHarness{environmentHarness: newEnvironmentHarness(t)}
	crate, err := h.st.CreateCrate(h.ctx, store.CrateInput{Name: "Modes"})
	if err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Title: "Modes", Repo: "app", BaseBranch: "main", State: core.TaskQueued}
	if err := h.st.CreateTask(h.ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.SetTaskCrate(h.ctx, task.ID, crate.ID, nil); err != nil {
		t.Fatal(err)
	}
	h.workspace, h.crate, h.task = "/v1/workspaces/alpha/decision-mode", "/v1/crates/"+crate.ID+"/decision-mode", "/v1/tasks/"+task.ID+"/decision-mode"
	return h
}

func (h *decisionModeHarness) expect(response *httptest.ResponseRecorder, step, want string) {
	h.t.Helper()
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != want {
		h.t.Errorf("%s: %d %s, want 200 %s", step, response.Code, response.Body, want)
	}
}

// state is every stored choice as the routes serve it, with the count of
// recorded changes.
func (h *decisionModeHarness) state() string {
	h.t.Helper()
	var out strings.Builder
	for _, path := range []string{h.workspace, h.crate, h.task} {
		out.WriteString(h.want(http.StatusOK, http.MethodGet, path, "").Body.String())
	}
	taskID := strings.Split(h.task, "/")[3]
	for _, id := range []string{"", taskID} {
		events, err := h.st.ListEvents(h.ctx, id)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, event := range events {
			if event.Kind == store.DecisionModeChangedEvent {
				out.WriteString(event.ActorID + string(event.Payload) + "\n")
			}
		}
	}
	return out.String()
}

// withTaskDefaults adds what a workspace and a crate answer about new tasks. This
// server has no configuration, so only Ask asks for both approvals, and Auto
// and Product-only ask for neither. A task's answer has no such field.
func withTaskDefaults(path, setting string) string {
	if strings.HasPrefix(path, "/v1/tasks/") {
		return setting
	}
	defaults := `{"plan_state":"needed","merge_approval":true}`
	if !strings.Contains(setting, `"effective_mode":"ask"`) {
		defaults = `{"plan_state":"not_required","merge_approval":false}`
	}
	return strings.TrimSuffix(setting, "}") + `,"task_defaults":` + defaults + "}"
}

func TestDecisionModeRoutes(t *testing.T) {
	t.Parallel()
	h := newDecisionModeHarness(t)
	viewer := h.tokens[core.WorkspaceRoleViewer]
	for _, path := range []string{h.workspace, h.crate, h.task} {
		h.expect(h.do(viewer, http.MethodGet, path, ""), "nothing set", withTaskDefaults(path, `{"mode":null,"effective_mode":"ask","source":"default"}`))
	}
	put := func(path, mode, want string) {
		t.Helper()
		want = withTaskDefaults(path, want)
		h.expect(h.do(h.manager(), http.MethodPut, path, `{"mode":`+mode+`}`), "set "+path+" to "+mode, want)
		h.expect(h.do(viewer, http.MethodGet, path, ""), "read after set", want)
	}
	put(h.workspace, `"product_only"`, `{"mode":"product_only","effective_mode":"product_only","source":"workspace"}`)
	put(h.crate, `"auto"`, `{"mode":"auto","effective_mode":"auto","source":"crate"}`)
	h.expect(h.do(viewer, http.MethodGet, h.task, ""), "task under its crate", `{"mode":null,"effective_mode":"auto","source":"crate"}`)
	put(h.task, `"ask"`, `{"mode":"ask","effective_mode":"ask","source":"task"}`)
	put(h.task, `null`, `{"mode":null,"effective_mode":"auto","source":"crate"}`)
	put(h.crate, `null`, `{"mode":null,"effective_mode":"product_only","source":"workspace"}`)
	put(h.workspace, `"ask"`, `{"mode":"ask","effective_mode":"ask","source":"workspace"}`)

	// A dashboard session with its proof acts as its person.
	request := h.sessionPut(h.task, `{"mode":"auto"}`)
	request.Header.Set("X-Conveyor-CSRF", "1")
	request.Header.Set("Origin", oauthTestIssuer)
	h.expect(h.serve(request), "session", `{"mode":"auto","effective_mode":"auto","source":"task"}`)
}

func (h *decisionModeHarness) sessionPut(path, body string) *http.Request {
	request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	request.Header.Set("X-Workspace-ID", "alpha")
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
	return request
}

// Every refusal leaves the stored choices and the events as they were.
func TestDecisionModeRefusals(t *testing.T) {
	t.Parallel()
	h := newDecisionModeHarness(t)
	h.want(http.StatusOK, http.MethodPut, h.workspace, `{"mode":"auto"}`)
	created := h.want(http.StatusCreated, http.MethodPost, "/v1/workspaces/alpha/companions", `{"name":"Scout","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	var companion struct {
		BearerToken string `json:"bearer_token"`
	}
	decodeEnvironmentBody(t, created, &companion)
	if companion.BearerToken == "" {
		t.Fatal("the companion has no token")
	}
	before := h.state()
	refused := func(step string, response *httptest.ResponseRecorder, status int) {
		t.Helper()
		if response.Code != status {
			t.Errorf("%s: %d %s, want %d", step, response.Code, response.Body, status)
		}
		if after := h.state(); after != before {
			t.Fatalf("%s changed the state:\n%s\nwas\n%s", step, after, before)
		}
	}
	for level, path := range map[string]string{"workspace": h.workspace, "crate": h.crate, "task": h.task} {
		body := `{"mode":"product_only"}`
		for name, token := range map[string]string{
			"viewer": h.tokens[core.WorkspaceRoleViewer], "contributor": h.tokens[core.WorkspaceRoleContributor],
			"maintainer": h.tokens[core.WorkspaceRoleMaintainer], "other workspace": h.foreign,
		} {
			refused(level+" by "+name, h.do(token, http.MethodPut, path, body), http.StatusNotFound)
		}
		refused(level+" read by other workspace", h.do(h.foreign, http.MethodGet, path, ""), http.StatusNotFound)
		refused(level+" by Companion", h.do(companion.BearerToken, http.MethodPut, path, body), http.StatusUnauthorized)
		refused(level+" by unknown token", h.do("unknown", http.MethodPut, path, body), http.StatusUnauthorized)
		refused(level+" by session without proof", h.serve(h.sessionPut(path, body)), http.StatusForbidden)
		foreignOrigin := h.sessionPut(path, body)
		foreignOrigin.Header.Set("X-Conveyor-CSRF", "1")
		foreignOrigin.Header.Set("Origin", "https://elsewhere.example.test")
		refused(level+" by session from another origin", h.serve(foreignOrigin), http.StatusForbidden)
		for _, query := range []string{"?work_order_id=order", "?session_id=session", "?workspace_id=alpha&claimant_id=run"} {
			refused(level+" with "+query, h.do(h.manager(), http.MethodPut, path+query, body), http.StatusBadRequest)
		}
		for _, malformed := range []string{
			``, `null`, `"auto"`, `[]`, `{}`, `{"mode":""}`, `{"mode":"Auto"}`, `{"mode":"product-only"}`, `{"mode":"free"}`, `{"mode":1}`, `{"mode":["auto"]}`, `{"Mode":"auto"}`,
			`{"mode":"auto","mode":"ask"}`, `{"mode":"auto"} {}`, `{"mode":"auto","effective_mode":"auto"}`, `{"mode":"auto","work_order_id":"order","session_id":"session"}`,
		} {
			refused(level+" with body "+malformed, h.do(h.manager(), http.MethodPut, path, malformed), http.StatusBadRequest)
		}
		refused(level+" with a long body", h.do(h.manager(), http.MethodPut, path, `{"mode":"auto"`+strings.Repeat(" ", decisionModeBodyLimit)+`}`), http.StatusRequestEntityTooLarge)
		refused(level+" by POST", h.do(h.manager(), http.MethodPost, path, body), http.StatusMethodNotAllowed)
	}
	refused("workspace cleared", h.do(h.manager(), http.MethodPut, h.workspace, `{"mode":null}`), http.StatusBadRequest)
	refused("path and header disagree", h.do(h.manager(), http.MethodPut, "/v1/workspaces/beta/decision-mode", `{"mode":"auto"}`), http.StatusBadRequest)
	for _, path := range []string{"/v1/crates/missing/decision-mode", "/v1/tasks/missing/decision-mode"} {
		refused("missing "+path, h.do(h.manager(), http.MethodPut, path, `{"mode":"auto"}`), http.StatusNotFound)
		refused("missing "+path, h.do(h.manager(), http.MethodGet, path, ""), http.StatusNotFound)
	}

	// The general writes of a crate, a task and a workspace set no mode, whether
	// they refuse or ignore the field.
	crate, task := strings.TrimSuffix(h.crate, "/decision-mode"), strings.TrimSuffix(h.task, "/decision-mode")
	h.do(h.manager(), http.MethodPatch, crate, `{"mode":"product_only","decision_mode":"product_only"}`)
	h.do(h.manager(), http.MethodPost, task+"/policy", `{"decision_mode":"product_only","reason":"x","request_id":"r"}`)
	h.do(h.manager(), http.MethodPut, "/v1/workspace/config", `{"decision_mode":"product_only"}`)
	if after := h.state(); after != before {
		t.Fatalf("a general write changed a mode:\n%s\nwas\n%s", after, before)
	}

	// A person who loses the capability loses the act with the same token.
	owner := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: "owner", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: "user:owner", Role: core.ActorUser})
	if _, err := h.st.GrantWorkspaceRole(owner, "maintainer@example.test", "alpha", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	promoted := h.tokens[core.WorkspaceRoleMaintainer]
	h.expect(h.do(promoted, http.MethodPut, h.task, `{"mode":"ask"}`), "promoted", `{"mode":"ask","effective_mode":"ask","source":"task"}`)
	if _, err := h.st.GrantWorkspaceRole(owner, "maintainer@example.test", "alpha", core.WorkspaceRoleMaintainer); err != nil {
		t.Fatal(err)
	}
	before = h.state()
	refused("demoted", h.do(promoted, http.MethodPut, h.task, `{"mode":"product_only"}`), http.StatusNotFound)
}

// A server without an identity registry takes only its configured token, as it
// does for every other change.
func TestDecisionModeLegacyToken(t *testing.T) {
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	server := &Server{Store: st, BearerToken: "configured", Workspace: "test"}
	handler := server.Handler()
	put := func(token string) int {
		request := httptest.NewRequest(http.MethodPut, "/v1/tasks/missing/decision-mode", strings.NewReader(`{"mode":"auto"}`))
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Code
	}
	for token, want := range map[string]int{"": http.StatusUnauthorized, "other": http.StatusUnauthorized, "configured": http.StatusNotFound} {
		if got := put(token); got != want {
			t.Errorf("token %q: %d, want %d", token, got, want)
		}
	}
}

// No agent tool names a decision mode, so an agent connection has no way to
// change one.
func TestDecisionModeHasNoAgentTool(t *testing.T) {
	t.Parallel()
	h := newDecisionModeHarness(t)
	response := h.do(h.manager(), http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "claim_work_order") {
		t.Fatalf("tools/list: %d %.200s", response.Code, response.Body)
	}
	if strings.Contains(response.Body.String(), "decision_mode") {
		t.Error("an agent tool names a decision mode")
	}
}
