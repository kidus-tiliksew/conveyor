package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const environmentProposalsPath = "/v1/environment-proposals"

func environmentProposalBody(requestID, kind, environmentID, payload string) string {
	target := ""
	if environmentID != "" {
		target = `"environment_id":"` + environmentID + `",`
	}
	return `{"request_id":"` + requestID + `","kind":"` + kind + `",` + target + `"payload":` + payload + `}`
}

func (h *environmentHarness) contributor() string { return h.tokens[core.WorkspaceRoleContributor] }

func (h *environmentHarness) proposeChange(body string) store.EnvironmentProposal {
	h.t.Helper()
	response := h.do(h.contributor(), http.MethodPost, environmentProposalsPath, body)
	if response.Code != http.StatusCreated {
		h.t.Fatalf("propose: %d %s", response.Code, response.Body)
	}
	var p store.EnvironmentProposal
	decodeEnvironmentBody(h.t, response, &p)
	return p
}

// everything renders the proposals beside the records and events.
func (h *environmentHarness) everything() string {
	h.t.Helper()
	page, err := h.st.ListEnvironmentProposals(h.ctx, store.EnvironmentProposalQuery{Limit: store.EnvironmentProposalMaxLimit})
	requireOKHTTP(h.t, err)
	return h.recorded() + string(core.JSONPayload(page))
}

// environmentPersonActs is each act that only a workspace manager can do.
func environmentPersonActs(environmentID, keyID string, p store.EnvironmentProposal) []struct{ method, path, body string } {
	return append(environmentMutations(environmentID, keyID), struct{ method, path, body string }{http.MethodPost, environmentProposalsPath + "/" + p.ID + "/decision", `{"decision":"approve","digest":"` + p.Digest + `"}`})
}

// case: req-environments AC-8.1
// case: req-environments AC-9.1
func TestEnvironmentPersonActsRefuseAgentContext(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	environment := h.create(`{"name":"Production"}`)
	key := h.issue(environment.ID)
	p := h.proposeChange(environmentProposalBody("r1", "issue_key", environment.ID, `{"label":"watcher"}`))
	companion := h.companion()
	before := h.everything()
	for _, act := range environmentPersonActs(environment.ID, key.ID, p) {
		request := func(change func(*http.Request)) *httptest.ResponseRecorder {
			r := httptest.NewRequest(act.method, act.path, strings.NewReader(act.body))
			r.Header.Set("X-Workspace-ID", "alpha")
			change(r)
			return h.serve(r)
		}
		bearer := func(r *http.Request, token string) { r.Header.Add("Authorization", "Bearer "+token) }
		session := func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
			r.Header.Set("X-Conveyor-CSRF", "1")
			r.Header.Set("Origin", oauthTestIssuer)
		}
		for name, c := range map[string]struct {
			status int
			change func(*http.Request)
		}{
			"claim token beside a bearer":  {http.StatusForbidden, func(r *http.Request) { bearer(r, h.manager()); r.Header.Set("X-Conveyor-Client-Token", "claim") }},
			"claim token beside a session": {http.StatusForbidden, func(r *http.Request) { session(r); r.Header.Set("X-Conveyor-Client-Token", "claim") }},
			"empty claim token":            {http.StatusForbidden, func(r *http.Request) { session(r); r.Header["X-Conveyor-Client-Token"] = []string{""} }},
			"session ID in the query":      {http.StatusForbidden, func(r *http.Request) { bearer(r, h.manager()); r.URL.RawQuery = "session_id=s" }},
			"order in the query":           {http.StatusForbidden, func(r *http.Request) { session(r); r.URL.RawQuery = "work_order_id=o" }},
			"unreadable query, semicolon":  {http.StatusForbidden, func(r *http.Request) { bearer(r, h.manager()); r.URL.RawQuery = "work_order_id=o;" }},
			"unreadable query, escape":     {http.StatusForbidden, func(r *http.Request) { bearer(r, h.manager()); r.URL.RawQuery = "work_order_id=%zz" }},
			"two sessions": {http.StatusForbidden, func(r *http.Request) {
				session(r)
				r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
			}},
			"bearer beside a session":       {http.StatusForbidden, func(r *http.Request) { session(r); bearer(r, h.manager()) }},
			"two bearers":                   {http.StatusForbidden, func(r *http.Request) { bearer(r, h.manager()); bearer(r, h.manager()) }},
			"other scheme beside a session": {http.StatusForbidden, func(r *http.Request) { session(r); r.Header.Set("Authorization", "Basic eDp5") }},
			"Companion":                     {http.StatusUnauthorized, func(r *http.Request) { bearer(r, companion) }},
			"Companion beside a session":    {http.StatusUnauthorized, func(r *http.Request) { session(r); bearer(r, companion) }},
			"session without proof":         {http.StatusForbidden, func(r *http.Request) { session(r); r.Header.Del("X-Conveyor-CSRF") }},
			"contributor":                   {http.StatusNotFound, func(r *http.Request) { bearer(r, h.contributor()) }},
			"maintainer":                    {http.StatusNotFound, func(r *http.Request) { bearer(r, h.tokens[core.WorkspaceRoleMaintainer]) }},
			"other workspace":               {http.StatusNotFound, func(r *http.Request) { bearer(r, h.foreign) }},
			"no credential":                 {http.StatusUnauthorized, func(*http.Request) {}},
		} {
			if response := request(c.change); response.Code != c.status {
				t.Errorf("%s %s with %s: %d %s, want %d", act.method, act.path, name, response.Code, response.Body, c.status)
			}
		}
		if act.body == "" {
			continue
		}
		for _, field := range []string{"session_id", "work_order_id", "client_token", "actor"} {
			body := `{"` + field + `":"x",` + strings.TrimPrefix(act.body, "{")
			if response := h.do(h.manager(), act.method, act.path, body); response.Code != http.StatusBadRequest {
				t.Errorf("%s %s with %s in the body: %d %s", act.method, act.path, field, response.Code, response.Body)
			}
		}
	}
	if after := h.everything(); after != before {
		t.Fatalf("a refused act changed a record:\n%s\n%s", before, after)
	}
}

// The key revocation takes no body, so one that names a work order or a session
// is refused before the write, with or without a stated length.
//
// case: req-environments AC-8.1
func TestEnvironmentKeyRevocationRefusesABody(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	environment := h.create(`{"name":"Production"}`)
	key := h.issue(environment.ID)
	before := h.recorded()
	send := func(body string, length int64) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodDelete, "/v1/environments/"+environment.ID+"/keys/"+key.ID, strings.NewReader(body))
		request.ContentLength = length
		request.Header.Set("Authorization", "Bearer "+h.manager())
		request.Header.Set("X-Workspace-ID", "alpha")
		return h.serve(request)
	}
	for _, body := range []string{`{"session_id":"s"}`, `{"work_order_id":"o"}`, `{"client_token":"t"}`, `{}`, `x`, ` `} {
		for _, length := range []int64{int64(len(body)), -1} {
			if response := send(body, length); response.Code != http.StatusBadRequest {
				t.Errorf("body %q with length %d: %d %s", body, length, response.Code, response.Body)
			}
		}
	}
	for _, length := range []int64{environmentBodyLimit + 1, -1} {
		if response := send(strings.Repeat("x", environmentBodyLimit+1), length); response.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("large body with length %d: %d", length, response.Code)
		}
	}
	if _, err := h.st.CheckEnvironmentKey(t.Context(), key.Value); err != nil || h.recorded() != before {
		t.Fatalf("a refused revocation changed the key or an event: %v", err)
	}
	if response := send("", -1); response.Code != http.StatusNoContent {
		t.Fatalf("an empty body without a length: %d %s", response.Code, response.Body)
	}
	if _, err := h.st.CheckEnvironmentKey(t.Context(), key.Value); err == nil {
		t.Fatal("the key still works after its revocation")
	}
}

func (h *environmentHarness) companion() string {
	h.t.Helper()
	owner, err := h.st.VerifyPersonalAccessToken(h.ctx, h.manager())
	requireOKHTTP(h.t, err)
	connection, err := h.st.CreateCompanionConnection(store.WithActor(h.ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser}), "alpha", store.CompanionConnectionInput{Name: "helper", OwnerUserID: owner.ID, Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	requireOKHTTP(h.t, err)
	return connection.BearerToken
}

// case: req-environments AC-9.1
func TestEnvironmentAutoFixPolicy(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	environment := h.create(`{"name":"Production"}`)
	path := "/v1/environments/" + environment.ID + "/auto-fix"
	if environment.AutoFixEnabled {
		t.Fatal("a new environment has its policy on")
	}
	before := h.everything()
	for _, body := range []string{`{}`, `{"auto_fix_enabled":null}`, `{"auto_fix_enabled":"true"}`, `{"auto_fix_enabled":1}`, `{"auto_fix_enabled":true,"name":"x"}`, `{"auto_fix_enabled":false,"auto_fix_enabled":true}`} {
		h.want(http.StatusBadRequest, http.MethodPatch, path, body)
	}
	// No other write takes the policy.
	h.want(http.StatusBadRequest, http.MethodPost, "/v1/environments", `{"name":"Other","auto_fix_enabled":true}`)
	h.want(http.StatusBadRequest, http.MethodPatch, "/v1/environments/"+environment.ID, `{"auto_fix_enabled":true}`)
	h.want(http.StatusBadRequest, http.MethodPatch, "/v1/environments/"+environment.ID, `{"archived":false,"auto_fix_enabled":true}`)
	for _, kind := range []string{"create_environment", "update_environment"} {
		target := environment.ID
		if kind == "create_environment" {
			target = ""
		}
		h.want(http.StatusBadRequest, http.MethodPost, environmentProposalsPath, environmentProposalBody("r1", kind, target, `{"name":"Other","auto_fix_enabled":true}`))
	}
	if h.everything() != before {
		t.Fatal("a refused policy change wrote a record")
	}
	h.want(http.StatusNotFound, http.MethodPatch, "/v1/environments/env-000000-000000/auto-fix", `{"auto_fix_enabled":true}`)
	for _, enabled := range []bool{true, false} {
		var record store.EnvironmentRecord
		decodeEnvironmentBody(t, h.want(http.StatusOK, http.MethodPatch, path, fmt.Sprintf(`{"auto_fix_enabled":%t}`, enabled)), &record)
		if record.AutoFixEnabled != enabled {
			t.Fatalf("policy = %t, want %t", record.AutoFixEnabled, enabled)
		}
	}
	tasks, err := h.st.ListTasks(h.ctx)
	requireOKHTTP(t, err)
	if len(tasks) != 0 {
		t.Fatalf("the policy created %d tasks", len(tasks))
	}
}

// case: req-environments AC-8.1
func TestEnvironmentProposalRoutes(t *testing.T) {
	h := newEnvironmentHarness(t)
	logs := captureOAuthLogs(t)
	h.handler = h.server.Handler()
	environment := h.create(`{"name":"Production"}`)
	live := h.recorded()
	body := environmentProposalBody("r1", "issue_key", environment.ID, `{"label":"watcher"}`)
	p := h.proposeChange(body)
	if records, _ := h.st.ListEnvironmentRecords(h.ctx, store.EnvironmentListQuery{}); p.State != store.EnvironmentProposalPending || len(records[0].Keys) != 0 {
		t.Fatalf("proposed %+v with %+v", p, records)
	}
	// A manager's own proposal waits too, and a repeat answers 200.
	manager := h.do(h.manager(), http.MethodPost, environmentProposalsPath, environmentProposalBody("r1", "create_environment", "", `{"name":"Staging","preview_url":"https://staging.example.test"}`))
	if manager.Code != http.StatusCreated || !strings.Contains(manager.Body.String(), `"state":"pending"`) {
		t.Fatalf("manager's proposal: %d %s", manager.Code, manager.Body)
	}
	if repeat := h.do(h.contributor(), http.MethodPost, environmentProposalsPath, body); repeat.Code != http.StatusOK || !strings.Contains(repeat.Body.String(), p.ID) {
		t.Fatalf("repeat: %d %s", repeat.Code, repeat.Body)
	}
	viewer := h.tokens[core.WorkspaceRoleViewer]
	for path, status := range map[string]int{
		"": 200, "?state=pending&limit=1&offset=1": 200, "/" + p.ID: 200, "?state=open": 400, "?limit=101": 400, "?limit=1&limit=2": 400, "?session_id=s": 400, "/envp_missing": 404,
	} {
		if response := h.do(viewer, http.MethodGet, environmentProposalsPath+path, ""); response.Code != status {
			t.Errorf("viewer GET %s: %d %s", path, response.Code, response.Body)
		}
		if response := h.do(h.foreign, http.MethodGet, environmentProposalsPath+path, ""); response.Code != http.StatusNotFound {
			t.Errorf("foreign GET %s: %d", path, response.Code)
		}
	}
	if response := h.do(viewer, http.MethodPost, environmentProposalsPath, body); response.Code != http.StatusNotFound {
		t.Fatalf("viewer proposes: %d", response.Code)
	}
	before := h.everything()
	const secret = "cv_env_envkey_Ab3dE6gH9jK2mN5p_Ab3dE6gH9jK2mN5pQ8sT1vW4y"
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"conflict":                 {409, environmentProposalBody("r1", "issue_key", environment.ID, `{"label":"other"}`)},
		"no kind":                  {400, `{"request_id":"r2","payload":{}}`},
		"unknown kind":             {400, environmentProposalBody("r2", "auto_fix", environment.ID, `{}`)},
		"no payload":               {400, `{"request_id":"r2","kind":"issue_key"}`},
		"list payload":             {400, environmentProposalBody("r2", "issue_key", environment.ID, `[]`)},
		"key value":                {400, environmentProposalBody("r2", "issue_key", environment.ID, `{"label":"x","value":"`+secret+`"}`)},
		"key value as a name":      {400, environmentProposalBody("r2", "issue_key", environment.ID, `{"label":"x","`+secret+`":"y"}`)},
		"repeated field":           {400, environmentProposalBody("r2", "issue_key", environment.ID, `{"label":"x","label":"y"}`)},
		"unknown field":            {400, `{"request_id":"r2","kind":"issue_key","environment_id":"` + environment.ID + `","payload":{"label":"x"},"state":"approved"}`},
		"credential as a pipeline": {400, environmentProposalBody("r2", "deploy_pipeline", environment.ID, `{"repository":"app","pipeline":"glpat-abcdeabcdeabcdeabcde"}`)},
		"script":                   {400, environmentProposalBody("r2", "deploy_pipeline", environment.ID, `{"repository":"app","pipeline":"x","script":"rm"}`)},
		"link with a secret":       {400, environmentProposalBody("r2", "update_environment", environment.ID, `{"preview_url":"https://u:`+secret+`@example.test"}`)},
		"missing target":           {404, environmentProposalBody("r2", "issue_key", "env-000000-000000", `{"label":"x"}`)},
	} {
		if response := h.do(h.contributor(), http.MethodPost, environmentProposalsPath, c.body); response.Code != c.status || strings.Contains(response.Body.String(), secret) {
			t.Errorf("%s: %d %s, want %d", name, response.Code, response.Body, c.status)
		}
	}
	decision := environmentProposalsPath + "/" + p.ID + "/decision"
	for _, c := range []struct {
		status     int
		path, body string
	}{
		{400, decision, `{"decision":"approve"}`}, {400, decision, `{"decision":"later","digest":"` + p.Digest + `"}`}, {400, decision, `{"decision":"approve","digest":null}`},
		{409, decision, `{"decision":"approve","digest":"` + strings.Repeat("a", 64) + `"}`}, {404, environmentProposalsPath + "/envp_missing/decision", `{"decision":"approve","digest":"` + p.Digest + `"}`},
	} {
		h.want(c.status, http.MethodPost, c.path, c.body)
	}
	if h.everything() != before {
		t.Fatal("a refused request wrote a record")
	}
	approve := `{"decision":"approve","digest":"` + p.Digest + `","reason":"The watcher needs it."}`
	approved := h.want(http.StatusOK, http.MethodPost, decision, approve)
	var outcome store.EnvironmentProposalOutcome
	decodeEnvironmentBody(t, approved, &outcome)
	if approved.Header().Get("Cache-Control") != "no-store" || outcome.State != store.EnvironmentProposalApproved || outcome.Key == nil || outcome.Key.ID != outcome.ResultKeyID {
		t.Fatalf("approved: %v %+v", approved.Header(), outcome.EnvironmentProposal)
	}
	if verified, err := h.st.CheckEnvironmentKey(t.Context(), outcome.Key.Value); err != nil || verified.EnvironmentID != environment.ID {
		t.Fatalf("approved key: %+v %v", verified, err)
	}
	reads := []string{
		h.want(http.StatusOK, http.MethodPost, decision, approve).Body.String(), h.want(http.StatusOK, http.MethodGet, environmentProposalsPath, "").Body.String(),
		h.want(http.StatusOK, http.MethodGet, environmentProposalsPath+"/"+p.ID, "").Body.String(), h.want(http.StatusOK, http.MethodGet, "/v1/environments", "").Body.String(),
		h.do(h.contributor(), http.MethodPost, environmentProposalsPath, body).Body.String(), h.want(http.StatusConflict, http.MethodPost, decision, `{"decision":"reject","digest":"`+p.Digest+`"}`).Body.String(),
		h.everything(), logs.String(),
	}
	for i, read := range reads {
		if strings.Contains(read, outcome.Key.Value) || strings.Contains(read, "cv_env_") {
			t.Fatalf("read %d holds the key value", i)
		}
	}
	if live == h.recorded() {
		t.Fatal("the approval left no record")
	}
	// An edit of the target makes a later proposal stale.
	stale := h.proposeChange(environmentProposalBody("r3", "update_environment", environment.ID, `{"version_rule":null,"timing_window_minutes":5}`))
	h.want(http.StatusOK, http.MethodPatch, "/v1/environments/"+environment.ID, `{"name":"Prod"}`)
	if response := h.want(http.StatusConflict, http.MethodPost, environmentProposalsPath+"/"+stale.ID+"/decision", `{"decision":"approve","digest":"`+stale.Digest+`"}`); !strings.Contains(response.Body.String(), "environment_proposal_stale") {
		t.Fatalf("stale: %s", response.Body)
	}
}

// case: req-environments AC-8.1
func TestMCPEnvironmentProposals(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	environment := h.create(`{"name":"Production"}`)
	key := h.issue(environment.ID)
	call := func(token string, args map[string]any) (string, bool) {
		t.Helper()
		raw := core.JSONPayload(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": mcpProposeEnvironmentChange, "arguments": args}})
		response := h.do(token, http.MethodPost, "/mcp", string(raw))
		var envelope struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &envelope) != nil || len(envelope.Result.Content) == 0 {
			t.Fatalf("tool call: %d %s", response.Code, response.Body)
		}
		return envelope.Result.Content[0].Text, envelope.Result.IsError
	}
	args := func(change func(map[string]any)) map[string]any {
		sent := map[string]any{"workspace_id": "alpha", "request_id": "r1", "kind": "revoke_key", "environment_id": environment.ID, "payload": map[string]any{"key_id": key.ID}}
		if change != nil {
			change(sent)
		}
		return sent
	}
	before := h.everything()
	for name, c := range map[string]struct {
		token, want string
		change      func(map[string]any)
	}{
		"no workspace":    {h.contributor(), "workspace_id is required", func(a map[string]any) { delete(a, "workspace_id") }},
		"work order":      {h.contributor(), "does not take", func(a map[string]any) { a["work_order_id"] = "order" }},
		"approval":        {h.manager(), "does not take", func(a map[string]any) { a["state"] = "approved" }},
		"key value":       {h.contributor(), "invalid_environment", func(a map[string]any) { a["payload"] = map[string]any{"key_id": key.Value} }},
		"text payload":    {h.contributor(), "payload must be a JSON object", func(a map[string]any) { a["payload"] = "x" }},
		"missing target":  {h.contributor(), "environment_not_found", func(a map[string]any) { a["environment_id"] = "env-000000-000000" }},
		"viewer":          {h.tokens[core.WorkspaceRoleViewer], "", nil},
		"other workspace": {h.foreign, "", nil},
	} {
		if text, failed := call(c.token, args(c.change)); !failed || !strings.Contains(text, c.want) || strings.Contains(text, key.Value) {
			t.Errorf("%s: %t %s", name, failed, text)
		}
	}
	if h.everything() != before {
		t.Fatal("a refused call wrote a record")
	}
	// Even a manager's call only proposes.
	for _, token := range []string{h.contributor(), h.manager()} {
		if text, failed := call(token, args(nil)); failed || !strings.Contains(text, `"state":"pending"`) || !strings.Contains(text, `"created":true`) {
			t.Fatalf("proposal: %t %s", failed, text)
		}
	}
	if text, failed := call(h.contributor(), args(nil)); failed || !strings.Contains(text, `"created":false`) {
		t.Fatalf("repeat: %t %s", failed, text)
	}
	if _, err := h.st.CheckEnvironmentKey(t.Context(), key.Value); err != nil {
		t.Fatalf("a pending proposal revoked the key: %v", err)
	}
	viewer := h.tokens[core.WorkspaceRoleViewer]
	if page := readAs(t, h.handler, viewer, mcpListEnvironmentProposals, map[string]any{"workspace_id": "alpha", "state": "pending"}); page.Total != 2 || !strings.Contains(string(page.Items[0]), environment.ID) {
		t.Fatalf("listed %+v", page)
	}
	if page := readAs(t, h.handler, viewer, mcpListEnvironmentProposals, map[string]any{"workspace_id": "alpha", "state": "approved"}); page.Total != 0 {
		t.Fatalf("listed approved %+v", page)
	}
	refusalAs(t, h.handler, h.foreign, mcpListEnvironmentProposals, map[string]any{"workspace_id": "alpha"})
	var acts []string
	for _, tool := range mcpTools() {
		if name := tool["name"].(string); strings.Contains(name, "environment") || strings.Contains(name, "auto_fix") {
			acts = append(acts, name)
		}
	}
	slices.Sort(acts)
	if want := []string{"list_environment_proposals", "list_environments", "propose_environment_change"}; !slices.Equal(acts, want) {
		t.Fatalf("environment tools = %v, want %v", acts, want)
	}
}

// case: req-environments AC-4.1
func TestEnvironmentPreviewLinks(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	crate, err := h.st.CreateCrate(h.ctx, store.CrateInput{Name: "Wave"})
	requireOKHTTP(t, err)
	create := func(id, crateID string, state core.TaskState) core.Task {
		t.Helper()
		task := core.Task{ID: id, Workspace: "alpha", Title: id, Body: "work", Repo: "app", BaseBranch: "main", Branch: "conveyor/task-" + id, State: state}
		requireOKHTTP(t, h.st.CreateTask(h.ctx, task))
		if crateID != "" {
			_, err := h.st.SetTaskCrate(h.ctx, id, crateID, nil)
			requireOKHTTP(t, err)
		}
		return task
	}
	open, merged := create("task-open", crate.ID, core.TaskQueued), create("task-merged", "", core.TaskMerged)
	read := func(what string) map[string]map[string]json.RawMessage {
		t.Helper()
		out := map[string]map[string]json.RawMessage{}
		for name, path := range map[string]string{"open": "/v1/tasks/" + open.ID, "merged": "/v1/tasks/" + merged.ID, "crate": "/v1/crates/" + crate.ID, "verification": "/v1/tasks/" + open.ID + "/verification"} {
			out[name] = decodeFields(t, h.want(http.StatusOK, http.MethodGet, path, "").Body.Bytes())
		}
		viewer := h.tokens[core.WorkspaceRoleViewer]
		out["mcp open"] = decodeFields(t, readAs(t, h.handler, viewer, "get_task", map[string]any{"workspace_id": "alpha", "task_id": open.ID}).Items[0])
		out["mcp crate"] = decodeFields(t, readAs(t, h.handler, viewer, "get_crate", map[string]any{"workspace_id": "alpha", "crate_id": crate.ID}).Items[0])
		return out
	}
	expect := func(what string, want ...string) {
		t.Helper()
		for name, fields := range read(what) {
			var previews []feedback.EnvironmentRef
			if raw, present := fields["environment_previews"]; present != (len(want) > 0) {
				t.Fatalf("%s: %s read has previews: %t", what, name, present)
			} else if present {
				requireOKHTTP(t, json.Unmarshal(raw, &previews))
			}
			got := []string{}
			for _, preview := range previews {
				got = append(got, preview.Name+" "+preview.PreviewURL)
			}
			if !slices.Equal(got, append([]string{}, want...)) {
				t.Fatalf("%s: %s read shows %v, want %v", what, name, got, want)
			}
		}
	}
	expect("no environment")
	h.create(`{"name":"No link","tracked_branches":{"app":"main"}}`)
	h.create(`{"name":"Unrelated","preview_url":"https://unrelated.example.test"}`)
	h.create(`{"name":"Old","archived":true,"tracked_branches":{"app":"main"},"preview_url":"https://old.example.test"}`)
	expect("no related link")
	staging := h.create(`{"name":"staging","tracked_branches":{"app":"main"},"preview_url":"https://staging.example.test/"}`)
	key := h.issue(staging.ID)
	h.create(`{"name":"Canary","tracked_branches":{"app":"next"},"preview_url":"https://canary.example.test"}`)
	expect("two links", "Canary https://canary.example.test", "staging https://staging.example.test/")
	for name, fields := range read("keys") {
		if text := string(core.JSONPayload(fields)); strings.Contains(text, key.ID) || strings.Contains(text, "cv_env_") {
			t.Fatalf("the %s read holds key data", name)
		}
	}
	// The live status of a merged task names the link beside the environment.
	if fields := read("live")["merged"]; !strings.Contains(string(fields["environments_pending"]), "false") {
		t.Fatalf("merged read %s", core.JSONPayload(fields))
	}
	h.want(http.StatusOK, http.MethodPatch, "/v1/environments/"+staging.ID, `{"preview_url":""}`)
	expect("one link left", "Canary https://canary.example.test")
	for _, path := range []string{"/v1/tasks/" + open.ID, "/v1/crates/" + crate.ID, "/v1/tasks/" + open.ID + "/verification"} {
		if response := h.do(h.foreign, http.MethodGet, path, ""); response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "canary") {
			t.Fatalf("foreign %s: %d %s", path, response.Code, response.Body)
		}
	}
}

// deployReadCounter records which environments a read loads deploys for.
type deployReadCounter struct {
	store.Backend
	read [][]string
}

func (c *deployReadCounter) ReadFeedbackInputs(ctx context.Context, ids []string) (store.FeedbackInputs, error) {
	c.read = append(c.read, ids)
	return c.Backend.ReadFeedbackInputs(ctx, ids)
}

// A link that a tracked branch decides needs no deploy history.
func TestEnvironmentPreviewsReadFewDeploys(t *testing.T) {
	t.Parallel()
	h := newEnvironmentHarness(t)
	h.create(`{"name":"Tracked","tracked_branches":{"app":"main"},"preview_url":"https://tracked.example.test"}`)
	counter := &deployReadCounter{Backend: h.st}
	h.server.Store = counter
	previews := func() int {
		t.Helper()
		found, err := h.server.environmentPreviews(h.ctx, "app")
		requireOKHTTP(t, err)
		return len(found)
	}
	if found := previews(); found != 1 || len(counter.read) != 0 {
		t.Fatalf("%d links after deploy reads %v", found, counter.read)
	}
	other := h.create(`{"name":"Other","preview_url":"https://other.example.test"}`)
	if found := previews(); found != 1 || len(counter.read) != 1 || !slices.Equal(counter.read[0], []string{other.ID}) {
		t.Fatalf("%d links after deploy reads %v, want one read of %s", found, counter.read, other.ID)
	}
}

// A verification read shows the links beside the stored context and leaves the
// context as it is.
//
// case: req-environments AC-4.1
func TestVerificationContextShowsPreviewLinks(t *testing.T) {
	f := newFa2ddeVerification(t)
	stored := f.snapshot(t, f.contextID)
	read := func() (map[string]json.RawMessage, string) {
		t.Helper()
		response, _ := f.call(http.MethodGet, "get_verification_context", f.claimed(t, workorder.VerificationContextRequest{ContextID: f.contextID}))
		if response.Code != http.StatusOK {
			t.Fatalf("context: %d %s", response.Code, response.Body)
		}
		fields := decodeFields(t, response.Body.Bytes())
		previews := string(fields["environment_previews"])
		delete(fields, "environment_previews")
		return fields, previews
	}
	plain, none := read()
	if none != "" {
		t.Fatalf("previews without a link: %s", none)
	}
	task, err := f.backend.GetTask(f.ctx, f.order.TaskID)
	requireOKHTTP(t, err)
	repositories, err := feedbackRepositories(f.ctx, f.backend)
	requireOKHTTP(t, err)
	if !slices.ContainsFunc(repositories, func(r feedback.Repository) bool { return r.Name == task.Repo }) {
		t.Fatalf("fixture repository %q is not in %v", task.Repo, repositories)
	}
	environment, err := f.backend.CreateEnvironment(f.ctx, store.EnvironmentInput{Name: "Preview", TrackedBranches: map[string]string{task.Repo: "main"}, PreviewURL: "https://preview.example.test"})
	requireOKHTTP(t, err)
	shown, previews := read()
	if want := `[{"id":"` + environment.ID + `","name":"Preview","preview_url":"https://preview.example.test"}]`; previews != want {
		t.Fatalf("previews = %s, want %s", previews, want)
	}
	if string(core.JSONPayload(shown)) != string(core.JSONPayload(plain)) {
		t.Fatal("the links changed the served context")
	}
	if string(core.JSONPayload(f.snapshot(t, f.contextID))) != string(core.JSONPayload(stored)) {
		t.Fatal("the read changed the stored context")
	}
}
