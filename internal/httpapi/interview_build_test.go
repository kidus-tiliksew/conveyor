package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// sentState is state as a client sends it, with an empty list for an absent one.
func sentState(t *testing.T, state core.InterviewState) json.RawMessage {
	t.Helper()
	raw, err := core.EncodeInterviewState(state)
	requireOKHTTP(t, err)
	return raw
}

// buildableInterview saves a draft that an agent wrote and that Build accepts, and
// returns its build path.
func (h *forumHarness) buildableInterview(change func(*core.InterviewState)) string {
	h.t.Helper()
	state := storetest.BuildableInterviewState()
	if change != nil {
		change(&state)
	}
	created := h.mcpOK(h.operator(), "create_interview", map[string]any{"workspace_id": "alpha", "state": sentState(h.t, state)})
	return interviewsPath + "/" + created["id"].(string) + "/build"
}

// buildRequest accepts the review at path with the named decisions as the
// person's own.
func (h *forumHarness) buildRequest(path string, mode any, owned ...string) map[string]any {
	h.t.Helper()
	view := h.want(http.StatusOK, h.operator(), http.MethodGet, path, "")
	review := view["review"].(map[string]any)
	refs := func(name string) []any {
		out := []any{}
		for _, item := range review[name].([]any) {
			out = append(out, item.(map[string]any)["ref"])
		}
		return out
	}
	return map[string]any{
		"expected_revision": review["revision"], "review_digest": review["review_digest"], "requirement_refs": refs("requirements"),
		"decision_refs": refs("decisions"), "human_reviewed_decision_ids": append([]string{}, owned...), "mode": mode,
	}
}

// written counts what a Build writes in the workspace.
func (h *forumHarness) written() [4]int {
	h.t.Helper()
	ctx := store.WithWorkspace(h.system, "alpha")
	requirements, err := h.st.ListRequirements(ctx, true)
	requireOKHTTP(h.t, err)
	decisions, err := h.st.ListDecisions(ctx)
	requireOKHTTP(h.t, err)
	tasks, err := h.st.ListTasks(ctx)
	requireOKHTTP(h.t, err)
	crates, err := h.st.ListCrates(ctx, store.CrateListQuery{})
	requireOKHTTP(h.t, err)
	return [4]int{len(requirements), len(decisions), len(tasks), len(crates)}
}

// case: req-product-level-work AC-1.1
func TestInterviewBuildOnce(t *testing.T) {
	h := newMCPForumHarness(t)
	var started []string
	h.server.OnCreate = func(_ context.Context, id string) { started = append(started, id) }
	mode := map[string]any{"mode": "product_only", "scope": "crate"}
	path := h.buildableInterview(func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: core.DecisionModeProductOnly, Scope: core.InterviewModeCrate}
	})
	request := h.buildRequest(path, mode, "old")
	first := h.want(http.StatusCreated, h.operator(), http.MethodPost, path, interviewRequest(t, request))
	result := first["result"].(map[string]any)
	if first["status"] != "built" || len(result["requirements"].([]any)) != 4 || len(result["decisions"].([]any)) != 3 || result["crate_id"] == "" || result["effective_mode"] != "product_only" ||
		result["built_by"] != store.UserActorID(h.users[core.WorkspaceRoleOperator]) {
		t.Fatalf("result = %v", first)
	}
	var tasks []string
	for _, item := range result["tasks"].([]any) {
		tasks = append(tasks, item.(map[string]any)["task_id"].(string))
	}
	if h.written() != [4]int{4, 3, 2, 1} || !slices.Equal(started, tasks) {
		t.Fatalf("written = %v, started %v, tasks %v", h.written(), started, tasks)
	}
	// A client that lost the answer sends the same request again.
	again := h.want(http.StatusOK, h.operator(), http.MethodPost, path, interviewRequest(t, request))
	read := h.want(http.StatusOK, h.operator(), http.MethodGet, path, "")
	for name, got := range map[string]map[string]any{"repeat": again, "read": read} {
		if interviewRequest(t, got) != interviewRequest(t, first) {
			t.Fatalf("%s = %v, want %v", name, got, first)
		}
	}
	request["human_reviewed_decision_ids"] = []string{"old", "standard"}
	if refused := h.want(http.StatusConflict, h.operator(), http.MethodPost, path, interviewRequest(t, request)); refused["error"] != "interview_built" {
		t.Fatalf("another request = %v", refused)
	}
	save := interviewRequest(t, map[string]any{"expected_revision": 1, "state": sentState(t, storetest.BuildableInterviewState())})
	if refused := h.want(http.StatusConflict, h.operator(), http.MethodPut, strings.TrimSuffix(path, "/build"), save); refused["error"] != "interview_built" {
		t.Fatalf("a save after the Build = %v", refused)
	}
	if h.written() != [4]int{4, 3, 2, 1} || len(started) != 2 {
		t.Fatalf("a repeat wrote: %v, started %v", h.written(), started)
	}
}

// case: req-companion-connections AC-7.1
// case: req-factory-decisions AC-1.2
func TestInterviewBuildNeedsAPersonWithEveryPermission(t *testing.T) {
	h := newMCPForumHarness(t)
	_, companion := h.interviewCompanion("Builder", "run_interviews", "claim_work", "request_changes", "forum_participate")
	path := h.buildableInterview(nil)
	body := interviewRequest(t, h.buildRequest(path, nil, "old", "standard", "architecture"))
	for name, c := range map[string]struct {
		token  string
		path   string
		status int
	}{
		"nobody":              {"", path, http.StatusUnauthorized},
		"Companion":           {companion, path, http.StatusUnauthorized},
		"viewer":              {h.tokens[core.WorkspaceRoleViewer], path, http.StatusNotFound},
		"executor":            {h.tokens[core.WorkspaceRoleExecutor], path, http.StatusNotFound},
		"contributor":         {h.tokens[core.WorkspaceRoleContributor], path, http.StatusNotFound},
		"maintainer":          {h.tokens[core.WorkspaceRoleMaintainer], path, http.StatusNotFound},
		"another workspace":   {h.foreign, path, http.StatusNotFound},
		"interview elsewhere": {h.foreign, strings.Replace(path, "/alpha/", "/beta/", 1), http.StatusNotFound},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			text := ""
			if method == http.MethodPost {
				text = body
			}
			if response := h.do(c.token, method, c.path, text); response.Code != c.status {
				t.Errorf("%s %s = %d %s, want %d", method, name, response.Code, response.Body, c.status)
			}
		}
	}
	if h.written() != [4]int{} {
		t.Fatalf("a refused caller wrote %v", h.written())
	}
	// The Companion and a person who only drafts keep their work on the draft.
	draft := strings.TrimSuffix(path, "/build")
	for _, token := range []string{companion, h.tokens[core.WorkspaceRoleContributor]} {
		h.want(http.StatusOK, token, http.MethodGet, draft, "")
	}
	h.want(http.StatusCreated, h.operator(), http.MethodPost, path, body)
}

func TestInterviewBuildRefusesAnotherReview(t *testing.T) {
	h := newMCPForumHarness(t)
	path := h.buildableInterview(func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: core.DecisionModeAuto, Scope: core.InterviewModeWorkspace}
	})
	base := func() map[string]any { return h.buildRequest(path, nil, "old", "standard", "architecture") }
	for name, c := range map[string]struct {
		change func(map[string]any)
		status int
		code   string
	}{
		"no digest":           {func(r map[string]any) { delete(r, "review_digest") }, 400, "invalid_request"},
		"a body text":         {func(r map[string]any) { r["requirements"] = []any{} }, 400, "invalid_request"},
		"a gate override":     {func(r map[string]any) { r["merge_approval"] = false }, 400, "invalid_request"},
		"null list":           {func(r map[string]any) { r["decision_refs"] = nil }, 400, "invalid_request"},
		"null reference":      {func(r map[string]any) { r["decision_refs"] = []any{nil} }, 400, "invalid_request"},
		"fraction":            {func(r map[string]any) { r["expected_revision"] = 1.5 }, 400, "invalid_request"},
		"mode with an ID":     {func(r map[string]any) { r["mode"] = map[string]any{"mode": "auto", "scope": "workspace", "id": "x"} }, 400, "invalid_request"},
		"mode not reviewed":   {func(r map[string]any) { r["mode"] = map[string]any{"mode": "product_only", "scope": "workspace"} }, 400, "invalid_mode"},
		"reference left out":  {func(r map[string]any) { r["requirement_refs"] = []any{} }, 400, "invalid_references"},
		"digest of another":   {func(r map[string]any) { r["review_digest"] = strings.Repeat("0", 64) }, 409, "interview_build_stale"},
		"decision unreviewed": {func(r map[string]any) { r["human_reviewed_decision_ids"] = []string{} }, 409, "decision_needs_person"},
	} {
		request := base()
		c.change(request)
		if refused := h.want(c.status, h.operator(), http.MethodPost, path, interviewRequest(t, request)); refused["error"] != c.code || refused["message"] == "" {
			t.Errorf("%s = %v", name, refused)
		}
	}
	if response := h.do(h.operator(), http.MethodPost, path+"?session_id=s", interviewRequest(t, base())); response.Code != http.StatusBadRequest {
		t.Errorf("a request that names a session = %d", response.Code)
	}
	stale := base()
	saved := storetest.BuildableInterviewState()
	saved.Requirements[0].Text = "A receipt shows every item."
	h.want(http.StatusOK, h.operator(), http.MethodPut, strings.TrimSuffix(path, "/build"), interviewRequest(t, map[string]any{"expected_revision": 1, "state": sentState(t, saved)}))
	if refused := h.want(http.StatusConflict, h.operator(), http.MethodPost, path, interviewRequest(t, stale)); refused["error"] != "interview_build_stale" {
		t.Errorf("a review of an older draft = %v", refused)
	}
	if h.written() != [4]int{} {
		t.Fatalf("a refused request wrote %v", h.written())
	}
}

// An agent that drafts over MCP is the author, also with a person's credential.
func TestInterviewBuildShowsWhoWroteEachDecision(t *testing.T) {
	h := newMCPForumHarness(t)
	state := storetest.BuildableInterviewState()
	created := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": sentState(t, state)}))
	path := interviewsPath + "/" + created["id"].(string) + "/build"
	state.Decisions[2].Statement = "Name each order with a letter."
	h.mcpOK(h.operator(), "save_interview", map[string]any{"workspace_id": "alpha", "interview_id": strings.Split(path, "/")[5], "expected_revision": 1, "state": sentState(t, state)})
	var view interviewBuildView
	requireOKHTTP(t, json.Unmarshal(h.do(h.operator(), http.MethodGet, path, "").Body.Bytes(), &view))
	authors := map[string]core.DecisionParty{}
	for _, decision := range view.Review.Decisions {
		authors[decision.LocalID] = decision.AuthorKind
	}
	if authors["old"] != core.DecisionFactory || authors["standard"] != core.DecisionHuman {
		t.Fatalf("authors = %v", authors)
	}
}
