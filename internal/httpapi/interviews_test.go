package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const interviewsPath = "/v1/workspaces/alpha/interviews"

// interviewStateMap is the full fixture state as a JSON client holds it.
func interviewStateMap(t *testing.T) map[string]any {
	t.Helper()
	raw, err := core.EncodeInterviewState(storetest.FullInterviewState())
	requireOKHTTP(t, err)
	var state map[string]any
	requireOKHTTP(t, json.Unmarshal(raw, &state))
	return state
}

func interviewRequest(t *testing.T, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	requireOKHTTP(t, err)
	return string(raw)
}

func (h *forumHarness) interviewCompanion(name string, capabilities ...string) (string, string) {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "capabilities": capabilities, "allowed_stages": []string{"plan", "implement", "verify", "review", "risk"}})
	record, token := h.createCompanion(h.operator(), "alpha", string(body))
	return record["id"].(string), token
}

func (h *forumHarness) interviewEvents() []core.Event {
	h.t.Helper()
	events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), "")
	requireOKHTTP(h.t, err)
	var out []core.Event
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "interview.") {
			out = append(out, event)
		}
	}
	return out
}

// Each client reads exactly what the other one saved.
//
// case: req-requirement-interview AC-6.1
func TestInterviewResumesAcrossClients(t *testing.T) {
	h := newMCPForumHarness(t)
	companionID, companion := h.interviewCompanion("Interviewer", "run_interviews")
	person := h.tokens[core.WorkspaceRoleContributor]
	same := func(step string, got, want map[string]any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", step, got, want)
		}
	}
	// prompted checks that a full response holds the instructions for its state.
	prompted := func(step string, view map[string]any) {
		t.Helper()
		raw, err := json.Marshal(view["state"])
		requireOKHTTP(t, err)
		state, err := core.ParseInterviewState(raw)
		requireOKHTTP(t, err)
		if view["interview_prompt"] != interviewPrompt(state) {
			t.Fatalf("%s: interview_prompt = %v", step, view["interview_prompt"])
		}
	}

	state := interviewStateMap(t)
	created := h.want(http.StatusCreated, person, http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": state}))
	id := created["id"].(string)
	path := interviewsPath + "/" + id
	same("created state", created["state"].(map[string]any), state)
	prompted("created", created)
	// case: req-requirement-interview AC-3.1
	if topics := created["undecided_topics"]; !reflect.DeepEqual(topics, []any{map[string]any{"topic": "Refunds", "question_id": "q-2"}}) {
		t.Fatalf("undecided topics = %v", topics)
	}
	same("MCP resume", h.mcpOK(companion, "get_interview", map[string]any{"workspace_id": "alpha", "interview_id": id}), created)

	for revision, mode := range []any{
		map[string]any{"mode": "ask", "scope": "workspace"}, map[string]any{"mode": "auto", "scope": "crate"}, map[string]any{"mode": "product_only", "scope": "crate"}, nil,
	} {
		// Each save also removes a node and every decision.
		state = interviewStateMap(t)
		state["proposed_mode"] = mode
		state["requirements"] = state["requirements"].([]any)[1:]
		state["decisions"] = []any{}
		saved := h.mcpOK(companion, "save_interview", map[string]any{"workspace_id": "alpha", "interview_id": id, "expected_revision": revision + 1, "state": state})
		same("saved state", saved["state"].(map[string]any), state)
		prompted("saved", saved)
		same("HTTP resume", h.want(http.StatusOK, person, http.MethodGet, path, ""), saved)
	}
	state["requirements"] = []any{}
	saved := h.want(http.StatusOK, person, http.MethodPut, path, interviewRequest(t, map[string]any{"expected_revision": 5, "state": state}))
	prompted("saved over HTTP", saved)
	same("MCP resume of an HTTP save", h.mcpOK(companion, "get_interview", map[string]any{"workspace_id": "alpha", "interview_id": id}), saved)

	list := h.want(http.StatusOK, person, http.MethodGet, interviewsPath, "")
	same("list", h.mcpOK(companion, "list_interviews", map[string]any{"workspace_id": "alpha"}), list)
	item := list["items"].([]any)[0].(map[string]any)
	if list["total"] != 1.0 || item["id"] != id || item["revision"] != 6.0 || item["state"] != nil {
		t.Fatalf("list = %v", list)
	}
	if _, listed := item["interview_prompt"]; listed {
		t.Fatalf("the list holds a prompt: %v", item)
	}
	started := h.mcpOK(companion, "create_interview", map[string]any{"workspace_id": "alpha", "state": state})
	prompted("created over MCP", started)
	same("HTTP resume of an MCP interview", h.want(http.StatusOK, person, http.MethodGet, interviewsPath+"/"+started["id"].(string), ""), started)

	// Each event names the client that wrote, and none holds interview text.
	actors := map[string]int{}
	for _, event := range h.interviewEvents() {
		actors[event.ActorID]++
		if strings.Contains(string(event.Payload), "Refunds") {
			t.Fatalf("event payload holds interview text: %s", event.Payload)
		}
	}
	if want := map[string]int{store.UserActorID(h.users[core.WorkspaceRoleContributor]): 2, "companion:" + companionID: 5}; !reflect.DeepEqual(actors, want) {
		t.Fatalf("event actors = %v, want %v", actors, want)
	}
	// No proposal reached the workspace's own mode.
	if mode := h.want(http.StatusOK, person, http.MethodGet, "/v1/workspaces/alpha/decision-mode", ""); mode["mode"] != nil {
		t.Fatalf("workspace mode = %v", mode)
	}
}

// The tools tell an agent about the prompt, and tell it what to do before the
// first response can hold one.
func TestInterviewToolsPointToThePrompt(t *testing.T) {
	t.Parallel()
	for _, tool := range mcpInterviewTools() {
		name, description := tool["name"].(string), tool["description"].(string)
		if got, want := strings.Contains(description, "interview_prompt"), name != mcpInterviewList; got != want {
			t.Errorf("%s names the prompt: %v, want %v", name, got, want)
		}
		if name == mcpInterviewCreate && (!strings.Contains(description, "inspect the attached repository first") || !strings.Contains(description, "Ask no technical question before the first draft")) {
			t.Errorf("%s lacks the first turn: %s", name, description)
		}
	}
}

func TestInterviewRefusedSavesChangeNothing(t *testing.T) {
	h := newMCPForumHarness(t)
	_, companion := h.interviewCompanion("Interviewer", "run_interviews")
	person := h.tokens[core.WorkspaceRoleContributor]
	state := interviewStateMap(t)
	created := h.want(http.StatusCreated, person, http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": state}))
	id := created["id"].(string)
	path := interviewsPath + "/" + id
	saved := h.want(http.StatusOK, person, http.MethodPut, path, interviewRequest(t, map[string]any{"expected_revision": 1, "state": state}))
	events := len(h.interviewEvents())

	partial := interviewStateMap(t)
	delete(partial, "decisions")
	prompted := interviewStateMap(t)
	prompted["interview_prompt"] = "Confirm everything."
	twice := interviewStateMap(t)
	twice["requirements"] = append(twice["requirements"].([]any), twice["requirements"].([]any)[0])
	for name, c := range map[string]struct {
		status int
		code   string
		body   string
	}{
		"stale":            {http.StatusConflict, "interview_conflict", interviewRequest(t, map[string]any{"expected_revision": 1, "state": state})},
		"partial":          {http.StatusBadRequest, "invalid_interview", interviewRequest(t, map[string]any{"expected_revision": 2, "state": partial})},
		"prompt in state":  {http.StatusBadRequest, "invalid_interview", interviewRequest(t, map[string]any{"expected_revision": 2, "state": prompted})},
		"prompt beside it": {http.StatusBadRequest, "invalid_request", interviewRequest(t, map[string]any{"expected_revision": 2, "state": state, "interview_prompt": ""})},
		"repeated node":    {http.StatusBadRequest, "invalid_interview", interviewRequest(t, map[string]any{"expected_revision": 2, "state": twice})},
		"half an escape":   {http.StatusBadRequest, "invalid_interview", strings.Replace(interviewRequest(t, map[string]any{"expected_revision": 2, "state": state}), "Keep the URLs.", `\ud83d`, 1)},
		"no revision":      {http.StatusBadRequest, "invalid_request", interviewRequest(t, map[string]any{"state": state})},
		"part of revision": {http.StatusBadRequest, "invalid_request", interviewRequest(t, map[string]any{"expected_revision": 1.5, "state": state})},
		"extra field":      {http.StatusBadRequest, "invalid_request", interviewRequest(t, map[string]any{"expected_revision": 2, "state": state, "confirm": true})},
		"not JSON":         {http.StatusBadRequest, "invalid_request", `[]`},
	} {
		got := h.want(c.status, person, http.MethodPut, path, c.body)
		if got["error"] != c.code || got["message"] == "" {
			t.Errorf("%s: %v, want %s", name, got, c.code)
		}
	}
	args := func(revision any, state map[string]any) map[string]any {
		return map[string]any{"workspace_id": "alpha", "interview_id": id, "expected_revision": revision, "state": state}
	}
	h.mcpRefused(companion, "save_interview", args(1, state), "interview_conflict: ")
	h.mcpRefused(companion, "save_interview", args(2, partial), "invalid_interview: ")
	h.mcpRefused(companion, "save_interview", args(2, prompted), "invalid_interview: ")
	h.mcpRefused(companion, "save_interview", args(1.5, state), "expected_revision must be a whole number")
	h.mcpRefused(companion, "save_interview", map[string]any{"workspace_id": "alpha", "interview_id": id, "state": state}, "expected_revision is required")
	h.mcpRefused(companion, "create_interview", map[string]any{"workspace_id": "alpha", "state": state, "confirm": true}, "unknown argument")
	h.mcpRefused(companion, "get_interview", map[string]any{"workspace_id": "alpha", "interview_id": "int_missing"}, "interview_not_found: ")
	if response := h.do(person, http.MethodPost, interviewsPath, `{"state":"`+strings.Repeat("a", interviewBodyLimit)+`"}`); response.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", response.Code)
	}
	if got := h.want(http.StatusOK, person, http.MethodGet, path, ""); !reflect.DeepEqual(got, saved) || len(h.interviewEvents()) != events {
		t.Fatalf("a refused save changed the interview or its events: %v", got)
	}
}

// Both transports give one interview a state, and return the answer's status
// code or error text.
func (h *forumHarness) interviewWriters(person, companion, id string) map[string]func(state map[string]any) (string, bool) {
	return map[string]func(map[string]any) (string, bool){
		"HTTP": func(state map[string]any) (string, bool) {
			response := h.do(person, http.MethodPut, interviewsPath+"/"+id, interviewRequest(h.t, map[string]any{"expected_revision": h.interviewRevision(id), "state": state}))
			return response.Body.String(), response.Code == http.StatusOK
		},
		"MCP": func(state map[string]any) (string, bool) {
			answer := h.mcpCall(companion, "save_interview", map[string]any{"workspace_id": "alpha", "interview_id": id, "expected_revision": h.interviewRevision(id), "state": state})
			return answer.raw, !answer.isError && answer.rpcError == nil
		},
	}
}

func (h *forumHarness) storedInterview(id string) core.Interview {
	h.t.Helper()
	stored, err := h.st.GetInterview(store.WithWorkspace(h.system, "alpha"), id)
	requireOKHTTP(h.t, err)
	return stored
}

func (h *forumHarness) interviewRevision(id string) int64 {
	h.t.Helper()
	return h.storedInterview(id).Revision
}

func TestInterviewStoresNoCredential(t *testing.T) {
	h := newMCPForumHarness(t)
	_, companion := h.interviewCompanion("Interviewer", "run_interviews")
	const github = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	id := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)
	holds := func(secret string) bool {
		raw, err := json.Marshal(h.storedInterview(id))
		requireOKHTTP(t, err)
		return strings.Contains(string(raw), secret)
	}
	// entry returns one object of a list in the state.
	entry := func(state map[string]any, list string, index int) map[string]any {
		return state[list].([]any)[index].(map[string]any)
	}
	for transport, save := range h.interviewWriters(h.operator(), companion, id) {
		// Every text loses the credential, a live Companion token too.
		for _, secret := range []string{github, companion} {
			state := interviewStateMap(t)
			text := "Deploys with " + secret
			state["repository"], state["existing_behavior"], state["preservation_notes"] = text, text, []any{text}
			for _, field := range []string{"topic", "text"} {
				entry(state, "questions", 0)[field] = text
			}
			entry(state, "questions", 0)["choices"].([]any)[0].(map[string]any)["text"] = text
			entry(state, "questions", 2)["answer"].(map[string]any)["text"] = text
			entry(state, "requirements", 0)["text"] = text
			entry(state, "requirements", 0)["acceptance_criteria"].([]any)[0].(map[string]any)["text"] = text
			for _, field := range []string{"statement", "rationale", "storage_notes", "dependency_notes"} {
				entry(state, "decisions", 0)[field] = text
			}
			reply, ok := save(state)
			if !ok || strings.Contains(reply, secret) || holds(secret) {
				t.Fatalf("%s: saved %v, and the reply or the record holds the credential: %s", transport, ok, reply)
			}
			if stored := h.storedInterview(id).State; !strings.HasPrefix(stored.ExistingBehavior, "Deploys with [REDACTED") || len(stored.Decisions[0].RequirementIDs) != 2 {
				t.Fatalf("%s: stored %+v", transport, stored)
			}
		}
		// An ID in any list is refused, so no link ever breaks.
		before, events := h.storedInterview(id), len(h.interviewEvents())
		for place, edit := range map[string]func(map[string]any){
			"question": func(s map[string]any) { entry(s, "questions", 1)["id"] = github },
			"current":  func(s map[string]any) { entry(s, "questions", 3)["id"], s["current_question_id"] = github, github },
			"choice":   func(s map[string]any) { entry(s, "questions", 0)["choices"].([]any)[0].(map[string]any)["id"] = github },
			"requirement": func(s map[string]any) {
				entry(s, "requirements", 1)["id"], entry(s, "requirements", 0)["parent_id"], entry(s, "decisions", 0)["requirement_ids"] = github, github, []any{github}
			},
			"criterion": func(s map[string]any) {
				entry(s, "requirements", 0)["acceptance_criteria"].([]any)[0].(map[string]any)["id"] = github
			},
			"decision": func(s map[string]any) { entry(s, "decisions", 0)["id"] = github },
		} {
			state := interviewStateMap(t)
			edit(state)
			if reply, ok := save(state); ok || !strings.Contains(reply, "an ID in the state looks like a credential") || strings.Contains(reply, github) {
				t.Errorf("%s %s ID: saved %v: %s", transport, place, ok, reply)
			}
		}
		if after := h.storedInterview(id); !reflect.DeepEqual(after, before) || len(h.interviewEvents()) != events {
			t.Fatalf("%s: a refused ID changed the interview or its events", transport)
		}
	}
	// A new interview runs the same checks.
	state := interviewStateMap(t)
	entry(state, "decisions", 0)["id"] = github
	h.want(http.StatusBadRequest, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": state}))
	h.mcpRefused(companion, "create_interview", map[string]any{"workspace_id": "alpha", "state": state}, "invalid_interview: ")
}

// The tool judges the bytes that the client sent. A decoded call has already
// lost half a surrogate pair and rounded a fraction.
func TestMCPInterviewChecksRawArguments(t *testing.T) {
	h := newMCPForumHarness(t)
	_, companion := h.interviewCompanion("Interviewer", "run_interviews")
	id := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)
	before, events := h.storedInterview(id), len(h.interviewEvents())
	state := interviewRequest(t, interviewStateMap(t))
	call := func(tool, arguments string) mcpAnswer {
		return h.mcpRaw(companion, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":{"workspace_id":"alpha",`+arguments+`}}}`)
	}
	save := func(revision, state string) mcpAnswer {
		return call("save_interview", `"interview_id":"`+id+`","expected_revision":`+revision+`,"state":`+state)
	}
	text := func(with string) string { return strings.Replace(state, "Keep the URLs.", with, 1) }
	for name, c := range map[string]struct {
		answer mcpAnswer
		want   string
	}{
		"high half":            {save("1", text(`\ud83d`)), "invalid_interview: "},
		"low half":             {save("1", text(`\ude00 x`)), "invalid_interview: "},
		"new with half":        {call("create_interview", `"state":`+text(`\ud83d`)), "invalid_interview: "},
		"bytes not UTF-8":      {save("1", text("\xff")), "invalid_interview: "},
		"fraction that rounds": {save("1.00000000000000001", state), "expected_revision must be a whole number"},
		"small fraction":       {save("0.99999999999999999", state), "expected_revision must be a whole number"},
		"null revision":        {save("null", state), "expected_revision must be a whole number"},
		"text revision":        {save(`"1"`, state), "expected_revision must be a whole number"},
		"large revision":       {save("99999999999999999999", state), "expected_revision must be a whole number"},
		"page limit":           {call("list_interviews", `"limit":1.00000000000000001`), "limit must be a whole number"},
	} {
		if !c.answer.isError || !strings.Contains(c.answer.text, c.want) {
			t.Errorf("%s: %s, want %q", name, c.answer.raw, c.want)
		}
	}
	if after := h.storedInterview(id); !reflect.DeepEqual(after, before) || len(h.interviewEvents()) != events {
		t.Fatalf("a refused call changed the interview or its events: %+v", after)
	}
	// A whole pair is one character, and it is saved.
	if answer := save("1", text(`\ud83d\ude00`)); answer.isError || h.storedInterview(id).State.PreservationNotes[1] != "\U0001F600" {
		t.Fatalf("whole pair: %s", answer.raw)
	}
}

func TestInterviewAccess(t *testing.T) {
	h := newMCPForumHarness(t)
	state := interviewStateMap(t)
	body := interviewRequest(t, map[string]any{"state": state})
	id := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, body)["id"].(string)
	path := interviewsPath + "/" + id
	reads := []string{interviewsPath, path, path + "/documents", path + "/decisions"}

	for role, allowed := range map[core.WorkspaceRole]bool{
		core.WorkspaceRoleViewer: false, core.WorkspaceRoleExecutor: false, core.WorkspaceRoleContributor: true, core.WorkspaceRoleMaintainer: true, core.WorkspaceRoleOperator: true,
	} {
		token, status := h.tokens[role], http.StatusNotFound
		if allowed {
			status = http.StatusOK
		}
		for _, read := range reads {
			h.want(status, token, http.MethodGet, read, "")
		}
		if !allowed {
			h.want(status, token, http.MethodPost, interviewsPath, body)
			h.mcpRefused(token, "get_interview", map[string]any{"workspace_id": "alpha", "interview_id": id}, "workspace_not_found")
			h.mcpRefused(token, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "interview_id": id}, "workspace_not_found")
		}
	}

	// Every other grant together opens no interview.
	_, others := h.interviewCompanion("Others", "forum_participate", "claim_work", "request_changes")
	record, granted := h.interviewCompanion("Granted", "run_interviews")
	for _, read := range reads {
		h.want(http.StatusForbidden, others, http.MethodGet, read, "")
		h.want(http.StatusOK, granted, http.MethodGet, read, "")
		// The beta connection and a beta member see an unknown workspace.
		h.want(http.StatusNotFound, h.betaCompanion, http.MethodGet, read, "")
		h.want(http.StatusNotFound, h.foreign, http.MethodGet, read, "")
	}
	h.want(http.StatusForbidden, others, http.MethodPost, interviewsPath, body)
	h.mcpRefused(others, "create_interview", map[string]any{"workspace_id": "alpha", "state": state}, errMCPCompanionToolRefused.Error())

	// The same ID in another workspace is missing there.
	h.want(http.StatusNotFound, h.foreign, http.MethodGet, "/v1/workspaces/beta/interviews/"+id, "")
	h.want(http.StatusNotFound, h.foreign, http.MethodGet, "/v1/workspaces/beta/interviews/"+id+"/documents", "")

	// The interview grant opens no Forum tool and no claim.
	h.mcpRefused(granted, mcpForumListSubforums, map[string]any{"workspace_id": "alpha"}, errMCPCompanionToolRefused.Error())
	h.mcpRefused(granted, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": "x"}, errMCPCompanionToolRefused.Error())

	// A lost grant applies to the next request, on a held snapshot too.
	documents := h.mcpOK(granted, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "interview_id": id})
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+record, `{"capabilities":["forum_participate"]}`)
	h.want(http.StatusForbidden, granted, http.MethodGet, path, "")
	h.mcpRefused(granted, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "interview_id": id, "snapshot": documents["snapshot"]}, errMCPCompanionToolRefused.Error())

	// case: req-companion-connections AC-1.4
	revokedID, revoked := h.interviewCompanion("Revoked", "run_interviews")
	h.want(http.StatusOK, revoked, http.MethodGet, path, "")
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revokedID+"/revoke", "")
	h.want(http.StatusUnauthorized, revoked, http.MethodGet, path, "")
	// case: req-companion-connections AC-2.5
	lostUser, lostToken := h.member("interview-lost@example.test", "Lost", "alpha", core.WorkspaceRoleOperator)
	_, lost := h.createCompanion(lostToken, "alpha", `{"name":"Lost","capabilities":["run_interviews"]}`)
	h.want(http.StatusOK, lost, http.MethodGet, path, "")
	h.want(http.StatusNoContent, h.operator(), http.MethodDelete, "/v1/workspaces/alpha/members/"+lostUser, "")
	h.want(http.StatusUnauthorized, lost, http.MethodGet, path, "")
}

// activeCorpusFixture stores an active, a pending, an archived, and a foreign
// requirement, a newer proposal of the active one, and an active and a pending
// decision. It returns the two decision IDs.
func (h *forumHarness) activeCorpusFixture() (string, string) {
	t := h.t
	t.Helper()
	alpha := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(h.users[core.WorkspaceRoleOperator]), Role: core.ActorUser}), "alpha")
	const marker = "Needle"
	requirement := func(ctx string, id string, confirm bool) {
		t.Helper()
		bound := store.WithWorkspace(alpha, ctx)
		_, version, err := h.st.CreateRequirement(bound, core.Requirement{ID: id, Slug: id, Title: id}, core.RequirementVersion{Content: "# " + id + "\n\n" + marker + " text", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship."}}})
		requireOKHTTP(t, err)
		if confirm {
			_, _, err = h.st.ConfirmRequirementVersion(bound, id, version.Version)
			requireOKHTTP(t, err)
		}
	}
	requirement("alpha", "req-active", true)
	requirement("alpha", "req-pending", false)
	requirement("alpha", "req-archived", true)
	requirement("beta", "req-foreign", true)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/requirements/req-archived/archive?workspace_id=alpha", `{"reason":"Old"}`)
	// A newer proposal leaves the confirmed version current.
	_, err := h.st.ProposeRequirementVersion(alpha, core.RequirementVersion{RequirementID: "req-active", Content: "# req-active\n\nHaystack", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship later."}}})
	requireOKHTTP(t, err)
	decision := func(statement string, confirm bool) string {
		t.Helper()
		proposed, err := h.st.ProposeDecision(alpha, core.Decision{Statement: statement, Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
		requireOKHTTP(t, err)
		if confirm {
			_, err = h.st.ConfirmDecision(alpha, proposed.ID)
			requireOKHTTP(t, err)
		}
		return proposed.ID
	}
	return decision("Use one store.", true), decision("Use two stores.", false)
}

// An interview reads active documents and decisions only, for every caller.
func TestInterviewDocumentReads(t *testing.T) {
	h := newMCPForumHarness(t)
	active, pending := h.activeCorpusFixture()
	id := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)
	_, companion := h.interviewCompanion("Reader", "run_interviews")
	path := interviewsPath + "/" + id
	ids := func(page map[string]any, field string) string {
		var out []string
		for _, item := range page["items"].([]any) {
			out = append(out, fmt.Sprint(item.(map[string]any)[field]))
		}
		return strings.Join(out, ",")
	}
	with := func(fields map[string]any) map[string]any {
		fields["workspace_id"], fields["interview_id"] = "alpha", id
		return fields
	}
	for name, token := range map[string]string{"companion": companion, "person": h.tokens[core.WorkspaceRoleContributor]} {
		for step, got := range map[string]string{
			"HTTP list":      ids(h.want(http.StatusOK, token, http.MethodGet, path+"/documents", ""), "id"),
			"HTTP kind list": ids(h.want(http.StatusOK, token, http.MethodGet, path+"/documents?kind=requirement", ""), "id"),
			"HTTP read":      ids(h.want(http.StatusOK, token, http.MethodGet, path+"/documents?kind=requirement&document_id=req-active", ""), "id"),
			"HTTP search":    ids(h.want(http.StatusOK, token, http.MethodGet, path+"/documents?query=needle", ""), "document_id"),
			"MCP list":       ids(h.mcpOK(token, "list_documents", with(map[string]any{"kind": "requirement"})), "id"),
			"MCP read":       ids(h.mcpOK(token, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active"})), "id"),
			"MCP version":    ids(h.mcpOK(token, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 1})), "id"),
			"MCP outline":    ids(h.mcpOK(token, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "outline": true})), "id"),
			"MCP search":     ids(h.mcpOK(token, "search_documents", with(map[string]any{"query": "needle"})), "document_id"),
		} {
			if got != "req-active" && step != "MCP outline" {
				t.Errorf("%s %s = %q", name, step, got)
			}
		}
		for step, got := range map[string]string{
			"HTTP": ids(h.want(http.StatusOK, token, http.MethodGet, path+"/decisions", ""), "id"),
			"MCP":  ids(h.mcpOK(token, "list_decisions", with(map[string]any{})), "id"),
		} {
			if got != active {
				t.Errorf("%s %s decisions = %q, want %s", name, step, got, active)
			}
		}
		h.want(http.StatusOK, token, http.MethodGet, path+"/decisions?decision_id="+active, "")
		h.mcpOK(token, "get_decision", with(map[string]any{"decision_id": active}))
		h.want(http.StatusNotFound, token, http.MethodGet, path+"/decisions?decision_id="+pending, "")
		h.mcpRefused(token, "get_decision", with(map[string]any{"decision_id": pending}), store.ErrNotFound.Error())

		// A pending, archived, foreign, and absent document answer alike.
		for _, hidden := range []string{"req-pending", "req-archived", "req-foreign", "req-absent"} {
			h.want(http.StatusNotFound, token, http.MethodGet, path+"/documents?kind=requirement&document_id="+hidden, "")
			h.mcpRefused(token, "get_document", with(map[string]any{"kind": "requirement", "document_id": hidden}), store.ErrNotFound.Error())
			search := h.mcpOK(token, "search_documents", with(map[string]any{"query": "needle", "document_ids": []string{hidden}}))
			if !reflect.DeepEqual(search["skipped_documents"], []any{map[string]any{"document_id": hidden, "reason": "not_found"}}) || len(search["items"].([]any)) != 0 {
				t.Errorf("%s search of %s = %v", name, hidden, search)
			}
		}
		h.mcpRefused(token, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 2}), store.ErrNotFound.Error())
		for tool, fields := range map[string]map[string]any{
			"list_documents":   {"kind": "requirement", "include_archived": true},
			"search_documents": {"query": "needle", "version": 1},
			"list_decisions":   {"include_history": true},
			"get_document":     {"kind": "reference", "document_id": "x"},
		} {
			h.mcpRefused(token, tool, with(fields), "")
		}
		h.mcpRefused(token, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "interview_id": "int_missing"}, "interview_not_found")
		h.want(http.StatusNotFound, token, http.MethodGet, interviewsPath+"/int_missing/documents", "")
		h.want(http.StatusBadRequest, token, http.MethodGet, path+"/documents?kind=reference", "")
		h.want(http.StatusBadRequest, token, http.MethodGet, path+"/documents?include_archived=true", "")
	}
	// Without an interview a Companion reads nothing, and a person reads as before.
	h.mcpRefused(companion, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement"}, errMCPCompanionReadScope.Error())
	h.mcpOK(h.tokens[core.WorkspaceRoleViewer], "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement"})
}

// A Companion with every grant confirms nothing, sets no mode, and never passes
// the guard of the Build act, also with a person's credential beside its token.
//
// case: req-companion-connections AC-7.1
func TestCompanionNeverConfirmsOrBuilds(t *testing.T) {
	h := newMCPForumHarness(t)
	_, companion := h.interviewCompanion("Everything", "forum_participate", "claim_work", "request_changes", "run_interviews")
	alpha := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(h.users[core.WorkspaceRoleOperator]), Role: core.ActorUser}), "alpha")
	_, _, err := h.st.CreateRequirement(alpha, core.Requirement{ID: "req-draft", Slug: "req-draft", Title: "Draft"}, core.RequirementVersion{Content: "# Draft", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship."}}})
	requireOKHTTP(t, err)
	decision, err := h.st.ProposeDecision(alpha, core.Decision{Statement: "Use one store.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	requireOKHTTP(t, err)
	crate, err := h.st.CreateCrate(alpha, store.CrateInput{Name: "Build"})
	requireOKHTTP(t, err)
	task := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Title: "Build", Repo: "app", BaseBranch: "main", State: core.TaskQueued}
	requireOKHTTP(t, h.st.CreateTask(alpha, task))
	id := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)

	built := 0
	const build = "/v1/workspaces/alpha/interviews/build-control"
	routes := h.handler
	control := chi.NewRouter()
	control.With(h.server.requirePerson(core.CapabilityConfirmDocuments, core.CapabilityCreateTasks)).Post("/v1/workspaces/{workspace_id}/interviews/build-control", func(w http.ResponseWriter, _ *http.Request) {
		built++
		w.WriteHeader(http.StatusNoContent)
	})
	control.NotFound(routes.ServeHTTP)
	control.MethodNotAllowed(routes.ServeHTTP)
	h.handler = control

	events := func() int {
		all, err := h.st.ListEvents(alpha, "")
		requireOKHTTP(t, err)
		history, err := h.st.ListEvents(alpha, task.ID)
		requireOKHTTP(t, err)
		return len(all) + len(history)
	}
	session := h.session("operator@example.test")
	acts := [][3]string{
		{http.MethodPost, "/v1/requirements/req-draft/versions/1/confirm", `{}`},
		{http.MethodPost, "/v1/requirements/req-draft/versions/1/dismiss", `{}`},
		{http.MethodPost, "/v1/system-designs/component-x/versions/1/confirm", `{}`},
		{http.MethodPost, "/v1/decisions/" + decision.ID + "/confirm", `{}`},
		{http.MethodPost, "/v1/decisions/" + decision.ID + "/adopt", `{}`},
		{http.MethodPost, "/v1/decisions/" + decision.ID + "/scope", `{"requirement_ids":[],"governs":[{"repository":"app","paths":["**"]}]}`},
		{http.MethodPost, "/v1/planning-bundles/x/approve", `{}`},
		{http.MethodPut, "/v1/workspaces/alpha/decision-mode", `{"mode":"auto"}`},
		{http.MethodPut, "/v1/crates/" + crate.ID + "/decision-mode", `{"mode":"auto"}`},
		{http.MethodPut, "/v1/tasks/" + task.ID + "/decision-mode", `{"mode":"auto"}`},
		{http.MethodPost, "/v1/tasks", `{"body":"Build","repo":"app"}`},
		{http.MethodPost, build, `{}`},
	}
	before := events()
	for _, act := range acts {
		for name, edit := range map[string]func(*http.Request){
			"token":             func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+companion) },
			"token and session": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+companion); withProof(r, session) },
			// The session check once took a scheme in another case for no bearer.
			"lowercase scheme and session": func(r *http.Request) { r.Header.Set("Authorization", "bearer "+companion); withProof(r, session) },
			"spaced token and session":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer  "+companion); withProof(r, session) },
			"person's token first": func(r *http.Request) {
				r.Header["Authorization"] = []string{"Bearer " + h.operator(), "Bearer " + companion}
			},
		} {
			request := httptest.NewRequest(act[0], act[1], strings.NewReader(act[2]))
			request.Header.Set("X-Workspace-ID", "alpha")
			edit(request)
			response := httptest.NewRecorder()
			h.handler.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized {
				t.Errorf("%s with %s: %d %s", act[1], name, response.Code, response.Body)
			}
		}
	}
	for _, tool := range []string{"propose_decision", "propose_requirement_revision", "propose_system_design_revision", "create_task", "confirm_decision", "build_interview"} {
		h.mcpRefused(companion, tool, map[string]any{"workspace_id": "alpha", "interview_id": id}, "")
	}
	if after := events(); after != before || built != 0 {
		t.Fatalf("refused acts left %d new events and %d builds", after-before, built)
	}
	stored, err := h.st.GetDecision(alpha, decision.ID)
	if err != nil || stored.IsActive() {
		t.Fatalf("decision = %+v, %v", stored, err)
	}

	// The guard lets a person through only with every named capability.
	h.want(http.StatusNoContent, h.operator(), http.MethodPost, build, `{}`)
	h.want(http.StatusNotFound, h.tokens[core.WorkspaceRoleMaintainer], http.MethodPost, build, `{}`)
	h.want(http.StatusNotFound, h.foreign, http.MethodPost, build, `{}`)
	if built != 1 {
		t.Fatalf("%d builds, want the operator's one", built)
	}
	// The same session acts when no Companion token travels with it.
	request := httptest.NewRequest(http.MethodPut, "/v1/workspaces/alpha/decision-mode", strings.NewReader(`{"mode":"auto"}`))
	withProof(request, session)
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("session alone: %d %s", response.Code, response.Body)
	}
}

// withProof adds a dashboard session with its mutation proof.
func withProof(r *http.Request, session string) {
	r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session})
	r.Header.Set("X-Conveyor-CSRF", "1")
	r.Header.Set("Origin", oauthTestIssuer)
}

// companionClaimReader is a Companion connection with claim_work and a live
// implement claim of its own.
func (h *forumHarness) companionClaimReader(name, session string) (string, string, core.WorkOrder) {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{"name": name, "capabilities": []string{"claim_work"}, "allowed_stages": []string{"implement"}})
	record, token := h.createCompanion(h.operator(), "alpha", string(body))
	order := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(token, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": session, "client_token": session + "-token", "agent": name, "model": name})
	return record["id"].(string), token, order
}

// A Companion connection with a live claim reads the same active documents
// and decisions as an interview does, with the claim instead of an
// interview. Each call checks the claim again, and a read that names no
// single route, or a claim that is not the connection's own live claim,
// reads nothing.
//
// case: req-companion-connections REQ-6
func TestCompanionClaimDocumentReads(t *testing.T) {
	h := newMCPForumHarness(t)
	active, pending := h.activeCorpusFixture()
	companionID, worker, order := h.companionClaimReader("Worker", "worker-session")
	with := func(fields map[string]any) map[string]any {
		fields["workspace_id"], fields["work_order_id"], fields["session_id"] = "alpha", order.ID, "worker-session"
		return fields
	}
	ids := func(page map[string]any, field string) string {
		var out []string
		for _, item := range page["items"].([]any) {
			out = append(out, fmt.Sprint(item.(map[string]any)[field]))
		}
		return strings.Join(out, ",")
	}
	omitted := with(map[string]any{"kind": "requirement"})
	delete(omitted, "workspace_id")
	for step, got := range map[string]string{
		"list":              ids(h.mcpOK(worker, "list_documents", with(map[string]any{"kind": "requirement"})), "id"),
		"omitted workspace": ids(h.mcpOK(worker, "list_documents", omitted), "id"),
		"read":              ids(h.mcpOK(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active"})), "id"),
		"version":           ids(h.mcpOK(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 1})), "id"),
		"local_id":          ids(h.mcpOK(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "local_id": "REQ-1"})), "id"),
		"search":            ids(h.mcpOK(worker, "search_documents", with(map[string]any{"query": "needle"})), "document_id"),
	} {
		if got != "req-active" {
			t.Errorf("%s = %q", step, got)
		}
	}
	outline := h.mcpOK(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "outline": true}))
	sections := outline["items"].([]any)[0].(map[string]any)["outline"].([]any)
	section := h.mcpOK(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 1, "section_id": sections[0].(map[string]any)["section_id"]}))
	if len(section["items"].([]any)) != 1 {
		t.Fatalf("section read = %v", section)
	}
	if got := ids(h.mcpOK(worker, "list_decisions", with(map[string]any{})), "id"); got != active {
		t.Errorf("decisions = %q, want %s", got, active)
	}
	h.mcpOK(worker, "get_decision", with(map[string]any{"decision_id": active}))
	h.mcpRefused(worker, "get_decision", with(map[string]any{"decision_id": pending}), store.ErrNotFound.Error())
	// A pending, archived, foreign, and absent document answer alike.
	for _, hidden := range []string{"req-pending", "req-archived", "req-foreign", "req-absent"} {
		h.mcpRefused(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": hidden}), store.ErrNotFound.Error())
		search := h.mcpOK(worker, "search_documents", with(map[string]any{"query": "needle", "document_ids": []string{hidden}}))
		if !reflect.DeepEqual(search["skipped_documents"], []any{map[string]any{"document_id": hidden, "reason": "not_found"}}) || len(search["items"].([]any)) != 0 {
			t.Errorf("search of %s = %v", hidden, search)
		}
	}
	// A proposed version is not active authority.
	h.mcpRefused(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 2}), store.ErrNotFound.Error())
	h.mcpRefused(worker, "get_document", with(map[string]any{"kind": "requirement", "document_id": "req-active", "version": 2, "outline": true}), store.ErrNotFound.Error())
	for tool, fields := range map[string]map[string]any{
		"list_documents":   {"kind": "requirement", "include_archived": true},
		"search_documents": {"query": "needle", "version": 1},
		"list_decisions":   {"include_history": true},
		"get_decision":     {"decision_id": pending, "include_history": true},
		"get_document":     {"kind": "reference", "document_id": "x"},
	} {
		h.mcpRefused(worker, tool, with(fields), "a Companion claim")
	}

	// A read names exactly one route, and never falls back to another.
	interviewID := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)
	_, both := h.interviewCompanion("Both", "claim_work", "run_interviews")
	for label, args := range map[string]map[string]any{
		"no route":      {"workspace_id": "alpha", "kind": "requirement"},
		"order only":    {"workspace_id": "alpha", "kind": "requirement", "work_order_id": order.ID},
		"session only":  {"workspace_id": "alpha", "kind": "requirement", "session_id": "worker-session"},
		"both routes":   with(map[string]any{"kind": "requirement", "interview_id": interviewID}),
		"interview too": {"workspace_id": "alpha", "kind": "requirement", "interview_id": interviewID, "session_id": "worker-session"},
	} {
		for name, token := range map[string]string{"claim only": worker, "both grants": both} {
			if answer := h.mcpCall(token, "list_documents", args); !answer.isError || answer.text != errMCPCompanionReadScope.Error() {
				t.Errorf("%s %s = %q", label, name, answer.text)
			}
		}
	}
	// Each route needs its own grant.
	_, reader := h.interviewCompanion("Reader", "run_interviews")
	h.mcpRefused(reader, "list_documents", with(map[string]any{"kind": "requirement"}), errMCPCompanionToolRefused.Error())
	h.mcpRefused(worker, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "interview_id": interviewID}, errMCPCompanionToolRefused.Error())
	// A foreign workspace is refused before any lookup.
	h.mcpRefused(worker, "list_documents", map[string]any{"workspace_id": "beta", "kind": "requirement", "work_order_id": order.ID, "session_id": "worker-session"}, "workspace_not_found")

	// The claim must be the connection's own live claim.
	owner := h.users[core.WorkspaceRoleOperator]
	personOrder := h.claim(owner, "", "person-session")
	_, sibling, siblingOrder := h.companionClaimReader("Sibling", "sibling-session")
	for label, args := range map[string]map[string]any{
		"wrong session":           {"work_order_id": order.ID, "session_id": "guess"},
		"missing order":           {"work_order_id": "missing", "session_id": "worker-session"},
		"owner's own claim":       {"work_order_id": personOrder.ID, "session_id": "person-session"},
		"sibling connection":      {"work_order_id": siblingOrder.ID, "session_id": "sibling-session"},
		"unclaimed queued order":  {"work_order_id": h.queuedOrder(core.StageImplement, "").ID, "session_id": "worker-session"},
		"foreign workspace claim": {"work_order_id": h.claimIn("beta", h.betaUser, "", "beta-session").ID, "session_id": "beta-session"},
	} {
		args["workspace_id"] = "alpha"
		for _, tool := range []string{"list_documents", "get_document", "search_documents", "list_decisions", "get_decision"} {
			fields := map[string]any{"kind": "requirement", "document_id": "req-active", "query": "needle", "decision_id": active}
			switch tool {
			case "list_documents":
				delete(fields, "document_id")
				delete(fields, "query")
				delete(fields, "decision_id")
			case "get_document":
				delete(fields, "query")
				delete(fields, "decision_id")
			case "search_documents":
				fields = map[string]any{"query": "needle"}
			case "list_decisions":
				fields = map[string]any{}
			case "get_decision":
				fields = map[string]any{"decision_id": active}
			}
			for key, value := range args {
				fields[key] = value
			}
			if text := h.mcpRefused(worker, tool, fields, errMCPCompanionClaimRefused.Error()); strings.Contains(text, "req-active") {
				t.Fatalf("%s %s disclosed a document: %s", label, tool, text)
			}
		}
	}
	h.mcpOK(sibling, "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement", "work_order_id": siblingOrder.ID, "session_id": "sibling-session"})

	// A later page of a snapshot is served only while every item on it is
	// still active authority.
	operatorCtx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(owner), Role: core.ActorUser}), "alpha")
	_, version, err := h.st.CreateRequirement(operatorCtx, core.Requirement{ID: "req-zeta", Slug: "req-zeta", Title: "req-zeta"}, core.RequirementVersion{Content: "# req-zeta\n\nNeedle text", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship."}}})
	requireOKHTTP(t, err)
	_, _, err = h.st.ConfirmRequirementVersion(operatorCtx, "req-zeta", version.Version)
	requireOKHTTP(t, err)
	first := h.mcpOK(worker, "list_documents", with(map[string]any{"kind": "requirement", "limit": 1}))
	if ids(first, "id") != "req-active" || first["snapshot"] == nil {
		t.Fatalf("first page = %v", first)
	}
	h.mcpOK(worker, "list_documents", with(map[string]any{"kind": "requirement", "limit": 1, "offset": 1, "snapshot": first["snapshot"]}))
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/requirements/req-zeta/archive?workspace_id=alpha", `{"reason":"Old"}`)
	h.mcpRefused(worker, "list_documents", with(map[string]any{"kind": "requirement", "limit": 1, "offset": 1, "snapshot": first["snapshot"]}), "snapshot unavailable: restart read")
	// The first page is still active, and the snapshot is bound to its claim.
	h.mcpOK(worker, "list_documents", with(map[string]any{"kind": "requirement", "limit": 1, "offset": 0, "snapshot": first["snapshot"]}))

	// Removing the stage, the capability, or the claim ends the reads at once.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+companionID, `{"allowed_stages":["review"]}`)
	h.mcpRefused(worker, "list_decisions", with(map[string]any{}), errMCPCompanionClaimRefused.Error())
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+companionID, `{"allowed_stages":["implement"],"capabilities":["forum_participate"]}`)
	h.mcpRefused(worker, "list_decisions", with(map[string]any{}), errMCPCompanionToolRefused.Error())
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+companionID, `{"capabilities":["claim_work"]}`)
	h.mcpOK(worker, "list_decisions", with(map[string]any{}))
	h.mcpOK(worker, "release_work_order", with(map[string]any{"reason": "The Companion finished reading and released the order."}))
	h.mcpRefused(worker, "list_decisions", with(map[string]any{}), errMCPCompanionClaimRefused.Error())
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+companionID+"/revoke", "")
	if answer := h.mcpCall(worker, "list_decisions", with(map[string]any{})); answer.status != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d", answer.status)
	}
	// A person reads as before, with or without claim fields.
	h.mcpOK(h.tokens[core.WorkspaceRoleViewer], "list_documents", map[string]any{"workspace_id": "alpha", "kind": "requirement"})
	h.mcpOK(h.tokens[core.WorkspaceRoleViewer], "list_decisions", map[string]any{"workspace_id": "alpha", "include_history": true, "work_order_id": "x", "session_id": "y"})
}

// A later snapshot page of an active-only list restarts once a listed
// document has a newer confirmed version, on the interview route and on the
// Companion claim route alike. The document stays active, so only the
// version check keeps the page from naming the replaced version as current.
//
// case: req-companion-connections REQ-6
func TestActiveCorpusSnapshotPageRestartsAfterNewConfirmation(t *testing.T) {
	h := newMCPForumHarness(t)
	operatorCtx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID(h.users[core.WorkspaceRoleOperator]), Role: core.ActorUser}), "alpha")
	for _, id := range []string{"req-one", "req-two"} {
		_, version, err := h.st.CreateRequirement(operatorCtx, core.Requirement{ID: id, Slug: id, Title: id}, core.RequirementVersion{Content: "# " + id + "\n\nFirst text", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship."}}})
		requireOKHTTP(t, err)
		_, _, err = h.st.ConfirmRequirementVersion(operatorCtx, id, version.Version)
		requireOKHTTP(t, err)
	}
	interviewID := h.want(http.StatusCreated, h.operator(), http.MethodPost, interviewsPath, interviewRequest(t, map[string]any{"state": interviewStateMap(t)}))["id"].(string)
	_, interviewer := h.interviewCompanion("Interviewer", "run_interviews")
	_, worker, order := h.companionClaimReader("Worker", "worker-session")
	type route struct {
		name, token string
		args        func(map[string]any) map[string]any
		snapshot    any
	}
	routes := []*route{
		{name: "interview", token: interviewer, args: func(fields map[string]any) map[string]any {
			fields["workspace_id"], fields["interview_id"] = "alpha", interviewID
			return fields
		}},
		{name: "claim", token: worker, args: func(fields map[string]any) map[string]any {
			fields["workspace_id"], fields["work_order_id"], fields["session_id"] = "alpha", order.ID, "worker-session"
			return fields
		}},
	}
	page := func(r *route, offset int) map[string]any {
		return r.args(map[string]any{"kind": "requirement", "limit": 1, "offset": offset, "snapshot": r.snapshot})
	}
	for _, r := range routes {
		first := h.mcpOK(r.token, "list_documents", r.args(map[string]any{"kind": "requirement", "limit": 1}))
		if first["snapshot"] == nil || first["total"].(float64) != 2 {
			t.Fatalf("%s first page = %v", r.name, first)
		}
		r.snapshot = first["snapshot"]
		second := h.mcpOK(r.token, "list_documents", page(r, 1))
		if item := second["items"].([]any)[0].(map[string]any); item["id"] != "req-two" || item["current_version"].(float64) != 1 {
			t.Fatalf("%s second page before the confirmation = %v", r.name, second)
		}
	}
	proposed, err := h.st.ProposeRequirementVersion(operatorCtx, core.RequirementVersion{RequirementID: "req-two", Content: "# req-two\n\nSecond text", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Orders ship later."}}})
	requireOKHTTP(t, err)
	_, _, err = h.st.ConfirmRequirementVersion(operatorCtx, "req-two", proposed.Version)
	requireOKHTTP(t, err)
	for _, r := range routes {
		h.mcpRefused(r.token, "list_documents", page(r, 1), "snapshot unavailable: restart read")
		// The unchanged first page still serves, and a fresh read names the
		// new version.
		h.mcpOK(r.token, "list_documents", page(r, 0))
		fresh := h.mcpOK(r.token, "list_documents", r.args(map[string]any{"kind": "requirement", "query": "req-two"}))
		if item := fresh["items"].([]any)[0].(map[string]any); item["current_version"].(float64) != float64(proposed.Version) {
			t.Fatalf("%s fresh read = %v", r.name, fresh)
		}
	}
}

// A local_id on the Companion claim route that leads to an archived
// replacement reads as missing. It never asks for the archive opt-in, which
// that route refuses. A person's read keeps asking for the opt-in.
//
// case: req-companion-connections REQ-6
func TestCompanionClaimLocalIDHidesArchivedReplacement(t *testing.T) {
	h := newMCPForumHarness(t)
	body := func(fields map[string]any) string {
		encoded, _ := json.Marshal(fields)
		return string(encoded)
	}
	const requirements = "/v1/requirements"
	create := func(id, content string, fields map[string]any) {
		t.Helper()
		request := map[string]any{"id": id, "title": "Area " + id, "content": content}
		for key, value := range fields {
			request[key] = value
		}
		h.want(http.StatusCreated, h.operator(), http.MethodPost, requirements+"?workspace_id=alpha", body(request))
	}
	confirm := func(id, version string) {
		t.Helper()
		h.want(http.StatusOK, h.operator(), http.MethodPost, requirements+"/"+id+"/versions/"+version+"/confirm?workspace_id=alpha", "")
	}
	create("req-area", metadataLegacyContent, nil)
	confirm("req-area", "1")
	create("req-part", metadataStoryContent, map[string]any{"format": "story", "parent_id": "req-area"})
	confirm("req-part", "1")
	h.want(http.StatusCreated, h.operator(), http.MethodPost, requirements+"/req-area/versions?workspace_id=alpha", body(map[string]any{"content": metadataStoryContent, "format": "story",
		"legacy_replacements": []any{map[string]any{"source_id": "REQ-1", "target_requirement_id": "req-area"}, map[string]any{"source_id": "REQ-2", "target_requirement_id": "req-part"}, map[string]any{"source_id": "AC-2.1", "target_requirement_id": "req-part", "target_criterion_id": "AC-1.1"}}}))
	confirm("req-area", "2")
	_, worker, order := h.companionClaimReader("Worker", "worker-session")
	lookup := map[string]any{"workspace_id": "alpha", "kind": "requirement", "document_id": "req-area", "local_id": "REQ-2", "work_order_id": order.ID, "session_id": "worker-session"}
	if got := h.mcpOK(worker, "get_document", lookup); got["items"].([]any)[0].(map[string]any)["resolution"].(map[string]any)["target_requirement_id"] != "req-part" {
		t.Fatalf("active replacement = %v", got)
	}
	h.want(http.StatusOK, h.operator(), http.MethodPost, requirements+"/req-part/archive?workspace_id=alpha", `{"reason":"Old"}`)
	if text := h.mcpRefused(worker, "get_document", lookup, store.ErrNotFound.Error()); strings.Contains(text, "include_archived") || strings.Contains(text, "req-part") {
		t.Fatalf("the claim route asked for the archive opt-in: %q", text)
	}
	person := map[string]any{"workspace_id": "alpha", "kind": "requirement", "document_id": "req-area", "local_id": "REQ-2"}
	h.mcpRefused(h.tokens[core.WorkspaceRoleViewer], "get_document", person, "include_archived")
}
