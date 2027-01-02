package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// mcpAnswer is one /mcp response: the HTTP status, the challenge header,
// the tool text, and whether the tool answered isError.
type mcpAnswer struct {
	status    int
	challenge string
	text      string
	isError   bool
	rpcError  *rpcError
	raw       string
}

// mcpRaw posts one JSON-RPC body to /mcp with token.
func (h *forumHarness) mcpRaw(token, body string) mcpAnswer {
	h.t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	answer := mcpAnswer{status: response.Code, challenge: response.Header().Get("WWW-Authenticate"), raw: response.Body.String()}
	if response.Code != http.StatusOK {
		return answer
	}
	var envelope struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *rpcError `json:"error"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		h.t.Fatalf("mcp body=%s: %v", response.Body, err)
	}
	answer.rpcError, answer.isError = envelope.Error, envelope.Result.IsError
	if len(envelope.Result.Content) == 1 {
		answer.text = envelope.Result.Content[0].Text
	}
	return answer
}

// mcpCall calls one tool over /mcp with token.
func (h *forumHarness) mcpCall(token, name string, args map[string]any) mcpAnswer {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.mcpRaw(token, string(body))
}

// mcpOK calls a tool and decodes its successful result.
func (h *forumHarness) mcpOK(token, name string, args map[string]any) map[string]any {
	h.t.Helper()
	answer := h.mcpCall(token, name, args)
	if answer.status != http.StatusOK || answer.isError || answer.rpcError != nil {
		h.t.Fatalf("%s: status=%d isError=%v rpc=%v text=%q raw=%s", name, answer.status, answer.isError, answer.rpcError, answer.text, answer.raw)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(answer.text), &result); err != nil {
		h.t.Fatalf("%s result %q: %v", name, answer.text, err)
	}
	return result
}

// mcpRefused calls a tool and requires an in-band refusal whose text holds
// want.
func (h *forumHarness) mcpRefused(token, name string, args map[string]any, want string) string {
	h.t.Helper()
	answer := h.mcpCall(token, name, args)
	if answer.status != http.StatusOK || !answer.isError || !strings.Contains(answer.text, want) {
		h.t.Fatalf("%s: status=%d isError=%v text=%q raw=%s, want refusal %q", name, answer.status, answer.isError, answer.text, answer.raw, want)
	}
	return answer.text
}

// newMCPForumHarness is the Forum harness with a work-order service, so
// the lifecycle tools run over /mcp.
func newMCPForumHarness(t *testing.T) *forumHarness {
	t.Helper()
	h := newForumHarness(t)
	stages := map[string]config.StageRoute{}
	for _, stage := range []string{"spec", "implement", "verify", "review"} {
		stages[stage] = config.StageRoute{Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"}
	}
	configFor := func(ctx context.Context) (*config.Config, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		return &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}, Routing: config.Routing{Stages: stages}}, nil
	}
	h.server.ConfigProvider = configFor
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	h.server.WorkOrders = &workorder.Service{Store: h.st, ConfigProvider: configFor, Pack: bundle}
	h.handler = h.server.Handler()
	return h
}

// threadIn creates a thread as token in workspace's general sub-forum.
func (h *forumHarness) threadIn(token, workspace, title, body string) map[string]any {
	h.t.Helper()
	payload, _ := json.Marshal(map[string]any{"subforum_id": "default-general", "title": title, "body": body})
	return h.want(http.StatusCreated, token, http.MethodPost, "/v1/workspaces/"+workspace+"/forum/threads", string(payload))
}

// queuedOrder creates a claimable order of stage for a fresh alpha task.
func (h *forumHarness) queuedOrder(stage core.Stage, assignee string) core.WorkOrder {
	h.t.Helper()
	ctx := store.WithWorkspace(h.system, "alpha")
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: "alpha", Repo: "app", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: stage, CreatedAt: time.Now().UTC(), PolicyVersion: 1}
	task.SetupContract = config.PolicyContract{MaxBounces: 3, VerifyStage: stage == core.StageVerify, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)},
		StageTimeouts: config.PolicyStageTimeouts{Spec: "30m", Implement: "4h", Verify: "1h", Review: "45m"}}
	const verifyHead = "0123456789abcdef0123456789abcdef01234567"
	if stage == core.StageVerify {
		task.ReviewedHeadSHA = verifyHead
	}
	if err := h.st.CreateTask(ctx, task); err != nil {
		h.t.Fatal(err)
	}
	jobID := id + "-" + string(stage) + "-1"
	if err := h.st.CreateJob(ctx, core.Job{ID: jobID, TaskID: id, State: core.JobPending, Stage: stage}); err != nil {
		h.t.Fatal(err)
	}
	order := core.WorkOrder{ID: jobID, JobID: jobID, TaskID: id, Stage: stage, State: core.WorkOrderQueued, ExecutionTimeoutText: "1h"}
	if stage == core.StageVerify {
		order.HeadSHA = verifyHead
	}
	if err := storetest.For(h.st).CreateWorkOrder(ctx, order); err != nil {
		h.t.Fatal(err)
	}
	if assignee != "" {
		if _, err := taskops.New(h.st).SetAssignee(ctx, id, assignee); err != nil {
			h.t.Fatal(err)
		}
	}
	return order
}

func (h *forumHarness) order(id string) core.WorkOrder {
	h.t.Helper()
	order, err := h.st.GetWorkOrder(store.WithWorkspace(h.system, "alpha"), id)
	if err != nil {
		h.t.Fatal(err)
	}
	return order
}

// TestMCPCompanionToolPolicyCoversInventory holds the Companion tool set to
// the published inventory: one static tools/list with unique names, the
// capability table, and the Companion policy name exactly the same tools,
// every policy row is never, forum_participate, claim_work, or run_interviews, and the
// allowed rows are exactly the tools of component-mcp-protocol v48
// invariant 43. A missing, zero, or unknown row fails closed.
func TestMCPCompanionToolPolicyCoversInventory(t *testing.T) {
	listed := map[string]bool{}
	for _, tool := range mcpTools() {
		name := tool["name"].(string)
		if listed[name] {
			t.Fatalf("tool %q is listed twice", name)
		}
		listed[name] = true
	}
	if len(listed) != 70 {
		t.Fatalf("tools/list holds %d tools, want 70", len(listed))
	}
	for name := range listed {
		if _, ok := mcpCapabilities[name]; !ok {
			t.Fatalf("tool %q has no capability row", name)
		}
		if _, ok := mcpCompanionToolPolicy[name]; !ok {
			t.Fatalf("tool %q has no Companion policy row", name)
		}
	}
	for name := range mcpCapabilities {
		if !listed[name] {
			t.Fatalf("capability row %q names no listed tool", name)
		}
	}
	// Each scoped read has two routes. The arguments choose one, and a read
	// that names both or neither is an argument error.
	interviewRoute := map[string]any{"interview_id": "int_x"}
	claimRoute := map[string]any{"work_order_id": "o", "session_id": "s"}
	allowed := map[string]core.Capability{}
	viaInterview := map[string]core.Capability{}
	for name, access := range mcpCompanionToolPolicy {
		if !listed[name] {
			t.Fatalf("Companion policy row %q names no listed tool", name)
		}
		switch access {
		case mcpCompanionNever, mcpCompanionForum, mcpCompanionClaim, mcpCompanionInterview, mcpCompanionScopedRead, mcpCompanionVerification:
		default:
			t.Fatalf("Companion policy row %q has value %q", name, access)
		}
		capability, err := mcpCompanionToolCapability(name, claimRoute)
		if err == nil {
			allowed[name] = capability
		} else if !errors.Is(err, errMCPCompanionToolRefused) {
			t.Fatalf("%s claim route: %v", name, err)
		}
		if capability, err := mcpCompanionToolCapability(name, interviewRoute); err == nil {
			viaInterview[name] = capability
		}
	}
	reads := []string{"list_documents", "get_document", "search_documents", "list_decisions", "get_decision"}
	want := map[string]core.Capability{}
	for _, name := range []string{"list_subforums", "list_forum_threads", "get_forum_thread", "create_forum_thread", "create_forum_comment"} {
		want[name] = core.CapabilityForumParticipate
	}
	for _, name := range []string{"claim_work_order", "renew_work_order", "release_work_order", "get_work_order", "refresh_work_order_context", "read_review_material", "read_artifact", "report_progress", "report_usage", "upload_transcript", "upload_implementer_evidence", "submit_plan", "request_plan_revision", "submit_for_review", "await_review", "submit_review_verdict", "submit_risk_rating"} {
		want[name] = core.CapabilityClaimWork
	}
	for _, name := range verificationTools {
		want[name] = core.CapabilityClaimWork
	}
	for _, name := range reads {
		want[name] = core.CapabilityClaimWork
	}
	wantInterview := map[string]core.Capability{}
	for name, capability := range want {
		if !slices.Contains(reads, name) {
			wantInterview[name] = capability
		}
	}
	for _, name := range append([]string{"create_interview", "list_interviews", "get_interview", "save_interview"}, reads...) {
		if !slices.Contains(reads, name) {
			want[name] = core.CapabilityRunInterviews
		}
		wantInterview[name] = core.CapabilityRunInterviews
	}
	if fmt.Sprint(allowed) != fmt.Sprint(want) {
		t.Fatalf("Companion tool set on the claim route = %v, want %v", allowed, want)
	}
	if fmt.Sprint(viaInterview) != fmt.Sprint(wantInterview) {
		t.Fatalf("Companion tool set on the interview route = %v, want %v", viaInterview, wantInterview)
	}
	for _, name := range reads {
		for _, args := range []map[string]any{{}, {"work_order_id": "o"}, {"session_id": "s"}, {"interview_id": "i", "work_order_id": "o", "session_id": "s"}, {"interview_id": "i", "session_id": "s"}} {
			if capability, err := mcpCompanionToolCapability(name, args); err == nil || errors.Is(err, errMCPCompanionToolRefused) {
				t.Fatalf("%s with %v admitted %q err=%v, want an argument error", name, args, capability, err)
			}
		}
	}
	// Negative controls: an unmapped tool, a zero row, and an unknown row
	// are refused.
	mcpCompanionToolPolicy["control_zero"] = ""
	mcpCompanionToolPolicy["control_unknown"] = mcpCompanionAccess(core.CapabilityRequestChanges)
	defer delete(mcpCompanionToolPolicy, "control_zero")
	defer delete(mcpCompanionToolPolicy, "control_unknown")
	for _, name := range []string{"control_unmapped", "control_zero", "control_unknown", "propose_decision", "submit_spec"} {
		if capability, err := mcpCompanionToolCapability(name, claimRoute); !errors.Is(err, errMCPCompanionToolRefused) {
			t.Fatalf("%s admitted with %q err=%v", name, capability, err)
		}
	}
}

// TestMCPCompanionCredentialAdmission proves the /mcp credential step for a
// Companion token: an active token is admitted and sees the one static tool
// list; an unknown, revoked, rotated, or owner-lost token, a missing
// verifier, and a cookie-only request answer the endpoint's 401 challenge;
// a verifier failure answers the plain-text 500; and a person's and an
// OAuth-shaped bearer keep their answers (component-mcp-protocol v48
// invariants 1, 3, and 4; component-companions invariant 3;
// req-companion-connections AC-1.3, AC-1.4, AC-2.5).
func TestMCPCompanionCredentialAdmission(t *testing.T) {
	h := newMCPForumHarness(t)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	person := h.mcpRaw(h.operator(), list)
	companion := h.mcpRaw(h.companion, list)
	if person.status != http.StatusOK || companion.status != http.StatusOK || person.raw != companion.raw {
		t.Fatalf("tools/list person=%d companion=%d same=%v", person.status, companion.status, person.raw == companion.raw)
	}
	for _, method := range []string{`{"jsonrpc":"2.0","id":2,"method":"ping"}`, `{"jsonrpc":"2.0","id":3,"method":"initialize"}`} {
		if got := h.mcpRaw(h.companion, method); got.status != http.StatusOK || got.rpcError != nil {
			t.Fatalf("%s = %d %s", method, got.status, got.raw)
		}
	}
	if got := h.mcpRaw(h.companion, `{"jsonrpc":"2.0","id":4,"method":"notifications/initialized"}`); got.status != http.StatusAccepted {
		t.Fatalf("notifications/initialized = %d", got.status)
	}
	if got := h.mcpRaw(h.companion, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"list_subforums","arguments":{},"extra":1}}`); got.rpcError == nil || got.rpcError.Code != -32602 {
		t.Fatalf("strict envelope = %s", got.raw)
	}
	if got := h.mcpRaw(h.companion, `{"jsonrpc":"2.0","id":6,"method":"nope"}`); got.rpcError == nil || got.rpcError.Code != -32601 {
		t.Fatalf("unknown method = %s", got.raw)
	}
	nonPost := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	nonPost.Header.Set("Authorization", "Bearer "+h.companion)
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, nonPost)
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != "POST" {
		t.Fatalf("GET /mcp = %d allow=%q", recorder.Code, recorder.Header().Get("Allow"))
	}

	invalidPerson := h.mcpRaw("cv_pat_not-a-token", list)
	if invalidPerson.status != http.StatusUnauthorized || invalidPerson.challenge == "" {
		t.Fatalf("invalid person token = %d %q", invalidPerson.status, invalidPerson.challenge)
	}
	revokedRecord, revoked := h.createCompanion(h.operator(), "alpha", `{"name":"Revoked","capabilities":["forum_participate","claim_work"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revokedRecord["id"].(string)+"/revoke", "")
	rotatedRecord, rotated := h.createCompanion(h.operator(), "alpha", `{"name":"Rotated","capabilities":["forum_participate","claim_work"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+rotatedRecord["id"].(string)+"/rotate-token", "")
	lostUser, lostToken := h.member("mcp-lost@example.test", "Lost", "alpha", core.WorkspaceRoleOperator)
	_, lost := h.createCompanion(lostToken, "alpha", `{"name":"Lost owner","capabilities":["forum_participate","claim_work"]}`)
	h.want(http.StatusNoContent, h.operator(), http.MethodDelete, "/v1/workspaces/alpha/members/"+lostUser, "")
	for name, token := range map[string]string{
		"unknown": store.CompanionTokenPrefix + "unknown_secret", "revoked": revoked, "rotated": rotated, "lost owner": lost,
	} {
		for _, body := range []string{list, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_subforums","arguments":{"workspace_id":"alpha"}}}`} {
			got := h.mcpRaw(token, body)
			if got.status != http.StatusUnauthorized || got.challenge != invalidPerson.challenge || strings.TrimSpace(got.raw) != "unauthorized" {
				t.Fatalf("%s token = %d challenge=%q body=%q", name, got.status, got.challenge, got.raw)
			}
		}
	}
	cookie := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(list))
	cookie.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.companion})
	recorder = httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, cookie)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("cookie-only = %d", recorder.Code)
	}

	verifier := h.server.CompanionStore
	h.server.CompanionStore = failingCompanionVerifier{CompanionStore: verifier}
	h.handler = h.server.Handler()
	if got := h.mcpRaw(h.companion, list); got.status != http.StatusInternalServerError || strings.TrimSpace(got.raw) != "credential verification failed" || strings.Contains(got.raw, "secret-host") {
		t.Fatalf("verifier failure = %d %q", got.status, got.raw)
	}
	h.server.CompanionStore = nil
	h.handler = h.server.Handler()
	if got := h.mcpRaw(h.companion, list); got.status != http.StatusUnauthorized || got.challenge != invalidPerson.challenge {
		t.Fatalf("missing verifier = %d %q", got.status, got.challenge)
	}
	h.server.CompanionStore = verifier
	h.handler = h.server.Handler()
	// A person's token still works beside a Companion token.
	if got := h.mcpRaw(h.operator(), list); got.status != http.StatusOK {
		t.Fatalf("person after Companion = %d", got.status)
	}
}

// TestMCPCompanionToolTableEveryGrant walks every listed tool with every
// combination of the four Companion grants. A tool outside the tool set,
// and a listed tool whose capability the connection lacks, answers exactly
// "not available to this Companion connection" and changes no order,
// thread, or event, even when the arguments name a live claim. A tool in
// the set with its capability held passes the check
// (component-mcp-protocol v48 invariant 43; req-companion-connections
// AC-2.2; req-security-boundaries AC-1.7).
func TestMCPCompanionToolTableEveryGrant(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerUser := h.users[core.WorkspaceRoleOperator]
	personOrder := h.claim(ownerUser, "", "table-person-session")
	thread := h.thread(h.operator(), "Table", "Table body")
	threadID := thread["id"].(string)
	grants := []string{"forum_participate", "claim_work", "request_changes", "run_interviews"}
	type snapshot struct {
		order  core.WorkOrder
		events int
		posts  int
	}
	take := func() snapshot {
		return snapshot{order: h.order(personOrder.ID), events: len(h.forumEvents("alpha")), posts: len(h.committedPosts())}
	}
	for mask := 0; mask < 1<<len(grants); mask++ {
		var held []string
		for index, grant := range grants {
			if mask&(1<<index) != 0 {
				held = append(held, grant)
			}
		}
		body, _ := json.Marshal(map[string]any{"name": fmt.Sprintf("Table %d", mask), "capabilities": append([]string{}, held...), "allowed_stages": []string{"implement"}})
		_, token := h.createCompanion(h.operator(), "alpha", string(body))
		for _, tool := range mcpTools() {
			name := tool["name"].(string)
			args := map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "table-person-session", "client_token": "table-person-session-token",
				"agent": "table", "model": "table", "message": "table", "task_id": personOrder.TaskID, "thread_id": threadID, "body": "Table reply"}
			if isMCPForumTool(name) {
				args = map[string]any{"workspace_id": "alpha"}
				switch name {
				case mcpForumGetThread:
					args["thread_id"] = threadID
				case mcpForumCreateThread:
					args["subforum_id"], args["title"], args["body"] = "default-general", "Table", "Table body"
				case mcpForumCreateComment:
					args["thread_id"], args["body"] = threadID, "Table reply"
				}
			}
			capability, capabilityErr := mcpCompanionToolCapability(name, args)
			permitted := capabilityErr == nil && slices.Contains(held, string(capability))
			before := take()
			answer := h.mcpCall(token, name, args)
			if answer.status != http.StatusOK || answer.rpcError != nil {
				t.Fatalf("grants %v %s: status=%d rpc=%v", held, name, answer.status, answer.rpcError)
			}
			refused := answer.isError && answer.text == errMCPCompanionToolRefused.Error()
			if refused == permitted {
				t.Fatalf("grants %v %s: permitted=%v answer isError=%v text=%q", held, name, permitted, answer.isError, answer.text)
			}
			if !permitted {
				after := take()
				if after.order.State != before.order.State || after.order.SessionID != before.order.SessionID || after.order.LeaseExpiresAt != before.order.LeaseExpiresAt ||
					after.order.Progress != before.order.Progress || after.events != before.events || after.posts != before.posts {
					t.Fatalf("grants %v %s changed state: before=%+v after=%+v", held, name, before, after)
				}
			}
		}
	}
}

// TestMCPCompanionWorkspaceIsolation proves that a Companion's call resolves
// to its connection's workspace: another workspace answers
// workspace_not_found on every tool before the tool set is checked, an
// omitted workspace_id is accepted only where the schema allows it, and a
// Forum read names only the connection's own rows
// (component-mcp-protocol v48 invariant 5).
func TestMCPCompanionWorkspaceIsolation(t *testing.T) {
	h := newMCPForumHarness(t)
	betaThread := h.threadIn(h.foreign, "beta", "Beta only", "Beta body")
	for _, tool := range mcpTools() {
		name := tool["name"].(string)
		for _, workspace := range []any{"beta", "missing", " alpha2", 7} {
			h.mcpRefused(h.companion, name, map[string]any{"workspace_id": workspace, "thread_id": betaThread["id"], "body": "x"}, "workspace_not_found: Conveyor cannot open this workspace. This request changed nothing. Next: The operator: Choose a workspace from your workspace list.")
		}
	}
	// A Forum read requires workspace_id, so omission is an argument error.
	h.mcpRefused(h.companion, mcpForumListThreads, map[string]any{}, "workspace_id is required")
	// A lifecycle tool whose schema requires workspace_id refuses omission;
	// one whose schema allows it resolves to the connection's workspace.
	h.mcpRefused(h.companion, "read_artifact", map[string]any{"work_order_id": "x", "session_id": "y", "artifact_id": "z"}, "workspace_id is required")
	h.mcpRefused(h.companion, "report_progress", map[string]any{"work_order_id": "missing-order", "session_id": "missing-session", "message": "m"}, store.ErrWorkOrderClaimLost.Error())
	// The connection reads only its own workspace's threads; a beta
	// thread is not found from alpha.
	h.mcpRefused(h.companion, mcpForumGetThread, map[string]any{"workspace_id": "alpha", "thread_id": betaThread["id"]}, "not_found:")
	listed := h.mcpOK(h.companion, mcpForumListThreads, map[string]any{"workspace_id": "alpha"})
	if listed["total"].(float64) != 0 {
		t.Fatalf("alpha list from Companion holds %v", listed)
	}
	// A beta Companion cannot read alpha.
	h.mcpRefused(h.betaCompanion, mcpForumListThreads, map[string]any{"workspace_id": "alpha"}, "workspace_not_found")
	beta := h.mcpOK(h.betaCompanion, mcpForumListThreads, map[string]any{"workspace_id": "beta"})
	if beta["total"].(float64) != 1 {
		t.Fatalf("beta list = %v", beta)
	}
}

// TestMCPCompanionClaimBinding proves the claim binding of
// component-mcp-protocol v48 invariant 8 over MCP: a Companion claims an
// eligible order as its owner's run:<owner> with its own attribution and
// keeps it; the owning person using the Companion's claim, the Companion
// using the person's claim, and a second connection of the same owner using
// the first's claim are each refused with a matching session and owner and
// change nothing; and a person's list hides the Companion's session.
func TestMCPCompanionClaimBinding(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerUser := h.users[core.WorkspaceRoleOperator]
	_, second := h.createCompanion(h.operator(), "alpha", `{"name":"Second","capabilities":["forum_participate","claim_work"],"allowed_stages":["implement"]}`)

	queued := h.queuedOrder(core.StageImplement, "")
	claimed := h.mcpOK(h.companion, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session", "client_token": "companion-secret",
		"agent": "scout", "model": "scout-model", "claimant_id": "run:someone-else", "lease_seconds": 600})
	if claimed["id"] != queued.ID {
		t.Fatalf("claim = %v", claimed)
	}
	stored := h.order(queued.ID)
	if stored.State != core.WorkOrderClaimed || stored.CompanionID != h.companionID || stored.ClaimantID != core.TaskRunClaimantID(ownerUser) || stored.SessionID != "companion-session" {
		t.Fatalf("stored claim = %+v", stored)
	}
	personOrder := h.claim(ownerUser, "", "person-session")

	lifecycle := func(order core.WorkOrder, session string) map[string]map[string]any {
		base := func(extra map[string]any) map[string]any {
			args := map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": session}
			for key, value := range extra {
				args[key] = value
			}
			return args
		}
		return map[string]map[string]any{
			"renew_work_order":      base(map[string]any{"lease_seconds": 900}),
			"report_progress":       base(map[string]any{"message": "progress"}),
			"report_usage":          base(map[string]any{"tokens_in": 1, "tokens_out": 1}),
			"get_work_order":        base(nil),
			"request_plan_revision": base(map[string]any{"rationale": "the plan is wrong"}),
			"upload_transcript":     base(map[string]any{"transcript": "transcript"}),

			"upload_implementer_evidence": base(map[string]any{"upload_id": "binding", "index": 0, "content": "eA==", "content_type": "image/png"}),

			"release_work_order": base(map[string]any{"reason": "release"}),
		}
	}
	unchanged := func(label string, before core.WorkOrder) {
		t.Helper()
		after := h.order(before.ID)
		if after.State != before.State || after.SessionID != before.SessionID || after.LeaseExpiresAt != before.LeaseExpiresAt || after.Progress != before.Progress || after.CompanionID != before.CompanionID {
			t.Fatalf("%s changed the order: before=%+v after=%+v", label, before, after)
		}
	}
	refusedBinding := func(label, token string, order core.WorkOrder, session string) {
		t.Helper()
		for name, args := range lifecycle(order, session) {
			before := h.order(order.ID)
			answer := h.mcpCall(token, name, args)
			if !answer.isError || !(strings.Contains(answer.text, store.ErrWorkOrderClaimUnauthorized.Error()) || strings.Contains(answer.text, "companion")) {
				t.Fatalf("%s %s: isError=%v text=%q", label, name, answer.isError, answer.text)
			}
			unchanged(label+" "+name, before)
		}
	}
	companionOrder := h.order(queued.ID)
	refusedBinding("person using the Companion's claim", h.operator(), companionOrder, "companion-session")
	refusedBinding("Companion using the person's claim", h.companion, personOrder, "person-session")
	refusedBinding("second connection using the first's claim", second, companionOrder, "companion-session")

	// The person's list hides the Companion's session though the claimant
	// is the person's own run:<owner>.
	listAnswer := h.mcpCall(h.operator(), "list_work_orders", map[string]any{"workspace_id": "alpha"})
	if strings.Contains(listAnswer.text, "companion-session") || !strings.Contains(listAnswer.text, "person-session") {
		t.Fatalf("person list exposes the Companion session or hides the person's: %s", listAnswer.text)
	}

	// The Companion's own claim works for each lifecycle tool, in order.
	h.mcpOK(h.companion, "renew_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session", "lease_seconds": 900})
	h.mcpOK(h.companion, "report_progress", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session", "message": "Companion progress."})
	contract := h.mcpOK(h.companion, "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session"})
	if contract["work_order"] == nil {
		t.Fatalf("contract = %v", contract)
	}
	if got := h.order(queued.ID); got.Progress != "Companion progress." {
		t.Fatalf("progress = %q", got.Progress)
	}
	if chunk := h.mcpOK(h.companion, "upload_implementer_evidence", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session",
		"upload_id": "own", "index": 0, "content": "eA==", "content_type": "image/png"}); chunk["next_index"] != 1.0 || chunk["received_bytes"] != 1.0 {
		t.Fatalf("Companion evidence chunk = %v", chunk)
	}
	h.mcpOK(h.companion, "release_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "companion-session", "reason": "The Companion stops, so the order returns to the queue."})
	if got := h.order(queued.ID); got.State == core.WorkOrderClaimed {
		t.Fatalf("released order = %+v", got)
	}
	// The person's own claim still works for the person.
	h.mcpOK(h.operator(), "report_progress", map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "person-session", "message": "Person progress."})

	// Direct dispatch applies the same binding as the wire.
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	connection, err := h.st.GetCompanionConnection(store.WithWorkspace(h.system, "alpha"), "alpha", h.companionID)
	if err != nil {
		t.Fatal(err)
	}
	request = request.WithContext(store.WithActor(withCompanionConnection(request.Context(), connection), core.CompanionActor(connection.ID, connection.OwnerUserID, "")))
	if _, err := h.server.callMCPTool(request, "report_progress", map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "person-session", "message": "x"}); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("direct Companion use of a person's claim = %v", err)
	}
	if _, err := h.server.callMCPTool(request, "create_task", map[string]any{"workspace_id": "alpha"}); !errors.Is(err, errMCPCompanionToolRefused) {
		t.Fatalf("direct Companion create_task = %v", err)
	}
}

// mcpPauseAfterAdmission runs pause once, right before the work-order
// service's first order update or transcript artifact write: after the
// service admitted the caller and before the guarded store write.
type mcpPauseAfterAdmission struct {
	store.Backend
	once  sync.Once
	pause func()
}

func (s *mcpPauseAfterAdmission) UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	s.once.Do(s.pause)
	return s.Backend.UpdateWorkOrderCommand(ctx, lease, order, commands...)
}

func (s *mcpPauseAfterAdmission) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	s.once.Do(s.pause)
	return s.Backend.ReportWorkOrderCommand(ctx, lease, report)
}

func (s *mcpPauseAfterAdmission) CreateArtifact(ctx context.Context, artifact core.Artifact, content []byte) (core.Artifact, error) {
	s.once.Do(s.pause)
	return s.Backend.CreateArtifact(ctx, artifact, content)
}

// TestMCPCompanionLateClaimCalls proves over /mcp that report_progress,
// report_usage, and upload_transcript admitted for one connection's claim
// fail when the claim is released, recovered, and reclaimed by another
// connection of the same owner under the same session before the store
// write. The replacement claim keeps its attribution, attempt, lease,
// progress, usage, and transcript. The live holder and a person on their
// own claim still call each tool (component-mcp-protocol v48 invariants 8
// and 43).
func TestMCPCompanionLateClaimCalls(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerUser := h.users[core.WorkspaceRoleOperator]
	secondConnection, second := h.createCompanion(h.operator(), "alpha", `{"name":"Second","capabilities":["forum_participate","claim_work"],"allowed_stages":["implement"]}`)
	secondID := secondConnection["id"].(string)
	service := h.server.WorkOrders
	ctx := store.WithWorkspace(h.system, "alpha")
	tools := map[string]map[string]any{
		"report_progress":   {"message": "Late progress."},
		"report_usage":      {"tokens_in": 911, "tokens_out": 922},
		"upload_transcript": {"transcript": "late transcript"},
	}
	for tool, extra := range tools {
		t.Run(tool, func(t *testing.T) {
			args := func(order core.WorkOrder) map[string]any {
				out := map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": order.SessionID}
				for key, value := range extra {
					out[key] = value
				}
				return out
			}
			admitted := h.claim(ownerUser, h.companionID, "late-session")
			var replacement core.WorkOrder
			kept := core.Transcript{JobID: admitted.JobID, URI: "artifact://replacement", RedactionStats: core.RedactionStats{Exact: 3}, CreatedAt: time.Now().UTC()}
			service.Store = &mcpPauseAfterAdmission{Backend: h.st, pause: func() {
				if _, err := storetest.ReleaseWorkerClaim(ctx, h.st, admitted.ID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
					t.Error(err)
					return
				}
				if _, err := storetest.RecoverWorkOrder(ctx, h.st, admitted.ID, "recover-"+admitted.ID, time.Hour); err != nil {
					t.Error(err)
					return
				}
				claimed, err := storetest.For(h.st).ClaimWorkOrder(ctx, admitted.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(ownerUser), OwnerUserID: ownerUser, CompanionID: secondID,
					SessionID: admitted.SessionID, ClientToken: "replacement-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
				if err != nil {
					t.Error(err)
					return
				}
				replacement = claimed
				holder := store.WithClaimBinding(store.WithActor(ctx, core.CompanionActor(secondID, ownerUser, "")), store.ClaimBinding{WorkOrderID: claimed.ID, SessionID: claimed.SessionID, ClaimantID: claimed.ClaimantID})
				if err := h.st.UpsertTranscript(holder, kept); err != nil {
					t.Error(err)
				}
			}}
			artifactsBefore, err := h.st.ListArtifacts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			answer := h.mcpCall(h.companion, tool, args(admitted))
			service.Store = h.st
			if !answer.isError || !strings.Contains(answer.text, store.ErrWorkOrderClaimUnauthorized.Error()) {
				t.Fatalf("the late %s: isError=%v text=%q", tool, answer.isError, answer.text)
			}
			// The refused call stored no artifact, not even one written before
			// the transcript pointer would have been refused.
			if artifactsAfter, err := h.st.ListArtifacts(ctx); err != nil || len(artifactsAfter) != len(artifactsBefore) {
				t.Fatalf("the late %s stored artifacts: before=%d after=%d err=%v", tool, len(artifactsBefore), len(artifactsAfter), err)
			}
			after := h.order(admitted.ID)
			if after.State != core.WorkOrderClaimed || after.CompanionID != secondID || after.AttemptID != replacement.AttemptID || !after.LeaseExpiresAt.Equal(replacement.LeaseExpiresAt) ||
				after.Progress != replacement.Progress || after.TokensIn != replacement.TokensIn || after.TokensOut != replacement.TokensOut || after.UsageReported != replacement.UsageReported {
				t.Fatalf("the late %s changed the replacement:\nbefore=%+v\nafter=%+v", tool, replacement, after)
			}
			if transcript, err := h.st.GetTranscript(ctx, admitted.JobID); err != nil || transcript.URI != kept.URI || transcript.RedactionStats != kept.RedactionStats {
				t.Fatalf("the late %s replaced the transcript: %+v err=%v", tool, transcript, err)
			}

			// The live holder and a person on their own claim keep the tool.
			h.mcpOK(second, tool, args(after))
			h.mcpOK(h.operator(), tool, args(h.claim(ownerUser, "", "own-session")))
		})
	}
}

// mcpPauseBeforeTaskLock runs pause once, right before the work-order
// service takes the task side-effect lock: after submit_for_review's first
// admission and before its admission and replay inside the lock.
type mcpPauseBeforeTaskLock struct {
	store.Backend
	once  sync.Once
	pause func()
}

func (s *mcpPauseBeforeTaskLock) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	s.once.Do(s.pause)
	return s.Backend.WithTaskSideEffectLock(ctx, taskID, fn)
}

// TestMCPCompanionLateSubmissionReplay proves the fourth review's fix over
// /mcp (component-mcp-protocol v48 invariant 8): submit_for_review admitted
// for one connection pauses before the task lock while another connection
// of the same owner reclaims the order under the same session and submits
// the same head. The paused caller is refused and receives no receipt or
// governance data, and the matching caller replays the recorded result
// without new writes.
func TestMCPCompanionLateSubmissionReplay(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerUser := h.users[core.WorkspaceRoleOperator]
	secondConnection, second := h.createCompanion(h.operator(), "alpha", `{"name":"Second","capabilities":["forum_participate","claim_work"],"allowed_stages":["implement"]}`)
	secondID := secondConnection["id"].(string)
	service := h.server.WorkOrders
	ctx := store.WithWorkspace(h.system, "alpha")
	const head = "0123456789abcdef0123456789abcdef01234567"
	admitted := h.claim(ownerUser, h.companionID, "submit-session")
	args := map[string]any{"workspace_id": "alpha", "work_order_id": admitted.ID, "session_id": admitted.SessionID, "head_sha": head}
	service.Store = &mcpPauseBeforeTaskLock{Backend: h.st, pause: func() {
		if _, err := storetest.ReleaseWorkerClaim(ctx, h.st, admitted.ID, "", core.WorkOrderRelease{SessionID: admitted.SessionID, Reason: "replaced", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
			t.Error(err)
			return
		}
		if _, err := storetest.RecoverWorkOrder(ctx, h.st, admitted.ID, "recover-"+admitted.ID, time.Hour); err != nil {
			t.Error(err)
			return
		}
		claimed, err := storetest.For(h.st).ClaimWorkOrder(ctx, admitted.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(ownerUser), OwnerUserID: ownerUser, CompanionID: secondID,
			SessionID: admitted.SessionID, ClientToken: "replacement-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
		if err != nil {
			t.Error(err)
			return
		}
		// The replacement submits the same head and its handoff advances the
		// stage, as a recorded submission does.
		claimed.State, claimed.HeadSHA = core.WorkOrderSubmitted, head
		if _, err := taskops.ExecuteWorkOrder(ctx, h.st, claimed.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
			return h.st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: claimed, EndedAt: time.Now().UTC()})
		}); err != nil {
			t.Error(err)
			return
		}
		if err := h.st.AppendEvent(ctx, core.Event{TaskID: claimed.TaskID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskQueued, "command": core.TaskStageAdvance})}); err != nil {
			t.Error(err)
		}
	}}
	answer := h.mcpCall(h.companion, "submit_for_review", args)
	service.Store = h.st
	if !answer.isError || !strings.Contains(answer.text, store.ErrWorkOrderClaimUnauthorized.Error()) || strings.Contains(answer.raw, "replayed") || strings.Contains(answer.raw, "governance") {
		t.Fatalf("the paused caller: isError=%v text=%q raw=%s", answer.isError, answer.text, answer.raw)
	}
	events, err := h.st.ListEvents(ctx, admitted.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	replay := h.mcpOK(second, "submit_for_review", args)
	if replay["replayed"] != true {
		t.Fatalf("the matching caller's replay = %v", replay)
	}
	after, err := h.st.ListEvents(ctx, admitted.TaskID)
	if err != nil || len(after) != len(events) {
		t.Fatalf("the replay wrote events: %d → %d err=%v", len(events), len(after), err)
	}
}

// TestMCPCompanionClaimAdmission proves that claim_work_order passes the
// Companion actor to the claim admission and adds no rule of its own: a
// stage outside allowed_stages, an assigned task (the owner included), an
// empty allowlist, and a connection without claim_work are refused with no
// claim; plan selects a spec order; a verify order can be claimed and only
// released; and a renewal after the stages change or the grant is removed
// is refused (component-mcp-protocol v48 invariant 43;
// req-companion-connections AC-2.3, AC-2.4; component-companions v4
// invariant 2).
func TestMCPCompanionClaimAdmission(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerUser := h.users[core.WorkspaceRoleOperator]
	claimArgs := func(order core.WorkOrder, session string) map[string]any {
		return map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": session, "client_token": session + "-secret", "agent": "scout", "model": "scout-model", "lease_seconds": 600}
	}
	refusedClaim := func(label, token string, order core.WorkOrder) {
		t.Helper()
		answer := h.mcpCall(token, "claim_work_order", claimArgs(order, label))
		if !answer.isError {
			t.Fatalf("%s: claim admitted: %s", label, answer.text)
		}
		if got := h.order(order.ID); got.State != core.WorkOrderQueued || got.SessionID != "" {
			t.Fatalf("%s: order changed: %+v", label, got)
		}
	}
	refusedClaim("review stage", h.companion, h.queuedOrder(core.StageReview, ""))
	refusedClaim("assigned to the owner", h.companion, h.queuedOrder(core.StageImplement, ownerUser))
	refusedClaim("assigned to another person", h.companion, h.queuedOrder(core.StageImplement, h.users[core.WorkspaceRoleExecutor]))
	_, noStages := h.createCompanion(h.operator(), "alpha", `{"name":"No stages","capabilities":["claim_work"]}`)
	refusedClaim("empty allowlist", noStages, h.queuedOrder(core.StageImplement, ""))
	if text := h.mcpRefused(h.noGrant, "claim_work_order", claimArgs(h.queuedOrder(core.StageImplement, ""), "no-grant"), "claim"); text == errMCPCompanionToolRefused.Error() {
		t.Fatalf("a connection with claim_work was refused by the tool set")
	}
	_, forumOnly := h.createCompanion(h.operator(), "alpha", `{"name":"Forum only","capabilities":["forum_participate"],"allowed_stages":["implement"]}`)
	forumOnlyOrder := h.queuedOrder(core.StageImplement, "")
	h.mcpRefused(forumOnly, "claim_work_order", claimArgs(forumOnlyOrder, "forum-only"), errMCPCompanionToolRefused.Error())

	planRecord, planner := h.createCompanion(h.operator(), "alpha", `{"name":"Planner","capabilities":["claim_work"],"allowed_stages":["plan","verify"]}`)
	spec := h.queuedOrder(core.StageSpec, "")
	h.mcpOK(planner, "claim_work_order", claimArgs(spec, "planner-spec"))
	if got := h.order(spec.ID); got.State != core.WorkOrderClaimed || got.CompanionID != planRecord["id"] {
		t.Fatalf("spec claim = %+v", got)
	}
	verify := h.queuedOrder(core.StageVerify, "")
	h.mcpOK(planner, "claim_work_order", claimArgs(verify, "planner-verify"))
	// A verification tool needs the claim's client token too.
	for _, name := range verificationTools {
		h.mcpRefused(planner, name, map[string]any{"workspace_id": "alpha", "work_order_id": verify.ID, "session_id": "planner-verify"}, "verification access refused")
	}
	h.mcpOK(planner, "release_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": verify.ID, "session_id": "planner-verify", "reason": "The Companion released the order before it verified anything."})
	// A released claim runs no verification tool.
	for _, name := range verificationTools {
		h.mcpRefused(planner, name, claimArgs(verify, "planner-verify"), "verification access refused")
	}

	// A renewal is judged again against the live connection.
	implement := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(h.companion, "claim_work_order", claimArgs(implement, "renewal"))
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+h.companionID, `{"allowed_stages":["review"]}`)
	renew := map[string]any{"workspace_id": "alpha", "work_order_id": implement.ID, "session_id": "renewal", "lease_seconds": 900}
	before := h.order(implement.ID)
	h.mcpRefused(h.companion, "renew_work_order", renew, "companion_stage_denied: The companion connection may not work the implement stage.")
	if got := h.order(implement.ID); got.LeaseExpiresAt != before.LeaseExpiresAt {
		t.Fatalf("refused renewal moved the lease")
	}
	h.want(http.StatusOK, h.operator(), http.MethodPatch, "/v1/workspaces/alpha/companions/"+h.companionID, `{"allowed_stages":["implement"],"capabilities":["forum_participate"]}`)
	h.mcpRefused(h.companion, "renew_work_order", renew, errMCPCompanionToolRefused.Error())
}

// TestMCPPersonClaimToolsUnchanged keeps a person's claim tools working as
// before beside Companion admission: an order with no Companion
// attribution is the person's own claim, and a second person is refused.
func TestMCPPersonClaimToolsUnchanged(t *testing.T) {
	h := newMCPForumHarness(t)
	operator := h.users[core.WorkspaceRoleOperator]
	queued := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(h.operator(), "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "person", "client_token": "person-secret", "agent": "person", "model": "person-model"})
	if got := h.order(queued.ID); got.CompanionID != "" || got.ClaimantID != core.TaskRunClaimantID(operator) {
		t.Fatalf("person claim = %+v", got)
	}
	h.mcpOK(h.operator(), "renew_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "person", "lease_seconds": 600})
	h.mcpOK(h.operator(), "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "person"})
	h.mcpRefused(h.tokens[core.WorkspaceRoleMaintainer], "report_progress", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "person", "message": "m"}, store.ErrWorkOrderClaimUnauthorized.Error())
}

// withCompanionConnection binds an authenticated Companion connection, as
// requireMCPEndpointAuth does, for a direct callMCPTool test.
func withCompanionConnection(ctx context.Context, connection store.CompanionConnection) context.Context {
	return context.WithValue(ctx, companionConnectionKey{}, connection)
}

// TestMCPCompanionRefreshContext proves that refresh_work_order_context
// serves a Companion's own live claim, and refuses the owning person and
// another connection of the same owner on that claim, with the same
// session (component-mcp-protocol v48 invariants 8 and 43).
func TestMCPCompanionRefreshContext(t *testing.T) {
	h := newMCPForumHarness(t)
	_, second := h.createCompanion(h.operator(), "alpha", `{"name":"Refresh second","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	queued := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(h.companion, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "refresh-session", "client_token": "refresh-secret",
		"agent": "scout", "model": "scout-model", "lease_seconds": 600})
	args := map[string]any{"workspace_id": "alpha", "work_order_id": queued.ID, "session_id": "refresh-session"}
	refreshed := h.mcpOK(h.companion, "refresh_work_order_context", args)
	if refreshed["observation_id"] == nil && refreshed["selection_revision"] == nil {
		t.Fatalf("refresh result = %v", refreshed)
	}
	before := h.order(queued.ID)
	for name, token := range map[string]string{"the owning person": h.operator(), "another connection of the same owner": second} {
		answer := h.mcpCall(token, "refresh_work_order_context", args)
		if !answer.isError || !strings.Contains(answer.text, store.ErrWorkOrderClaimUnauthorized.Error()) {
			t.Fatalf("%s: isError=%v text=%q", name, answer.isError, answer.text)
		}
	}
	if after := h.order(queued.ID); after.SessionID != before.SessionID || after.CompanionID != before.CompanionID || !after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) {
		t.Fatalf("a refused refresh changed the claim")
	}
	// A person's own claim still refreshes.
	personOrder := h.queuedOrder(core.StageImplement, "")
	h.mcpOK(h.operator(), "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "person-refresh", "client_token": "person-refresh-secret", "agent": "person", "model": "person-model"})
	h.mcpOK(h.operator(), "refresh_work_order_context", map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "person-refresh"})
	h.mcpRefused(h.companion, "refresh_work_order_context", map[string]any{"workspace_id": "alpha", "work_order_id": personOrder.ID, "session_id": "person-refresh"}, store.ErrWorkOrderClaimUnauthorized.Error())
}

// TestMCPOwnClaimToolsCompareThePersonalClaimant proves the sixth review's
// fix over /mcp (component-mcp-protocol v48 invariant 8): a person whose
// credential-derived run:<owner> is not the order's claimant is refused by
// every own-claim tool, even with the claim's own session, and changes
// nothing; the claimant's own owner keeps each tool.
func TestMCPOwnClaimToolsCompareThePersonalClaimant(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerID, ownerToken := h.member("claim-owner@example.test", "Claim owner", "alpha", core.WorkspaceRoleOperator)
	_, otherToken := h.member("other-person@example.test", "Other person", "alpha", core.WorkspaceRoleOperator)
	order := h.claim(ownerID, "", "shared-person-session")
	args := func(extra map[string]any) map[string]any {
		out := map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": order.SessionID}
		for key, value := range extra {
			out[key] = value
		}
		return out
	}
	for name, extra := range map[string]map[string]any{
		"renew_work_order":  {"lease_seconds": 900},
		"report_progress":   {"message": "Other progress."},
		"report_usage":      {"tokens_in": 1, "tokens_out": 1},
		"upload_transcript": {"transcript": "other transcript"},

		"upload_implementer_evidence": {"upload_id": "other", "index": 0, "content": "eA==", "content_type": "image/png"},

		"refresh_work_order_context": nil,
		"read_artifact":              {"artifact_id": "missing"},
		"await_review":               {"timeout_seconds": 1},
		"submit_for_review":          {"head_sha": "0123456789abcdef0123456789abcdef01234567"},
		"submit_risk_rating":         {"tier": "low", "rationale": "other"},
		"request_plan_revision":      {"rationale": "the plan is wrong"},
		"release_work_order":         {"reason": "release"},
	} {
		before := h.order(order.ID)
		answer := h.mcpCall(otherToken, name, args(extra))
		if !answer.isError || !strings.Contains(answer.text, store.ErrWorkOrderClaimUnauthorized.Error()) {
			t.Fatalf("%s by another person with the claim's session: isError=%v text=%q", name, answer.isError, answer.text)
		}
		if after := h.order(order.ID); after.State != before.State || after.ClaimantID != before.ClaimantID || after.AttemptID != before.AttemptID ||
			!after.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || after.Progress != before.Progress || after.TokensIn != before.TokensIn {
			t.Fatalf("%s by another person changed the order: before=%+v after=%+v", name, before, after)
		}
	}
	h.mcpOK(ownerToken, "report_progress", args(map[string]any{"message": "Own progress."}))
	h.mcpOK(ownerToken, "renew_work_order", args(map[string]any{"lease_seconds": 900}))
	h.mcpOK(ownerToken, "release_work_order", args(map[string]any{"reason": "The person stops, so the order returns to the queue."}))
}

// TestMCPRenewalRefusalIdentity proves the exact renew_work_order result over
// /mcp. A session another order holds, another person, and a missing order
// get one generic text item and nothing else, as for the other claim tools;
// an empty session gets the session_required refusal as text and as
// structured content (component-work-orders rule 2; req-refusal-next-step
// AC-1.4 and AC-1.6).
func TestMCPRenewalRefusalIdentity(t *testing.T) {
	h := newMCPForumHarness(t)
	ownerID, ownerToken := h.member("renewal-owner@example.test", "Renewal owner", "alpha", core.WorkspaceRoleOperator)
	_, otherToken := h.member("renewal-other@example.test", "Renewal other", "alpha", core.WorkspaceRoleOperator)
	live := h.claim(ownerID, "", "renewal-live-session")
	holder := h.claim(ownerID, "", "renewal-holder-session")
	args := func(order, session string) map[string]any {
		return map[string]any{"workspace_id": "alpha", "work_order_id": order, "session_id": session, "lease_seconds": 900}
	}
	result := func(answer mcpAnswer) map[string]any {
		t.Helper()
		var envelope map[string]any
		if answer.status != http.StatusOK || json.Unmarshal([]byte(answer.raw), &envelope) != nil {
			t.Fatalf("renewal answer = %+v", answer)
		}
		decoded, _ := envelope["result"].(map[string]any)
		return decoded
	}
	type record struct {
		Order  core.WorkOrder
		Events []core.Event
	}
	records := func() [2]record {
		t.Helper()
		var out [2]record
		for i, order := range []core.WorkOrder{live, holder} {
			events, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), order.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = record{h.order(order.ID), events}
		}
		return out
	}
	unauthorized, lost := store.ErrWorkOrderClaimUnauthorized.Error(), store.ErrWorkOrderClaimLost.Error()
	step := map[string]any{"actor": "this_agent", "text": "Send the session_id that claimed work order " + live.ID + ".", "tool": `renew_work_order({"work_order_id":"` + live.ID + `"})`}
	for _, test := range []struct {
		name, token, order, session, want string
		typed                             bool
	}{
		{"foreign", ownerToken, live.ID, holder.SessionID, unauthorized, false},
		{"other-claimant", otherToken, live.ID, live.SessionID, unauthorized, false},
		{"missing", ownerToken, "missing-order", holder.SessionID, unauthorized, false},
		{"missing-free", ownerToken, "missing-order", "free-session", lost, false},
		{"empty", ownerToken, live.ID, "", "", true},
		{"blank", ownerToken, live.ID, "  ", "", true},
	} {
		before := records()
		got := result(h.mcpCall(test.token, "renew_work_order", args(test.order, test.session)))
		if !test.typed {
			want := map[string]any{"content": []any{map[string]any{"type": "text", "text": test.want}}, "isError": true}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s renewal result = %v, want exactly %v", test.name, got, want)
			}
		} else {
			structured := map[string]any{"error": store.RefusalSessionRequired, "message": "The call has no session_id.", "unchanged": "This call did not extend a lease.", "next_step": step}
			content, _ := got["content"].([]any)
			if len(content) != 1 || got["isError"] != true || !reflect.DeepEqual(got["structuredContent"], structured) {
				t.Fatalf("%s renewal result = %v, want one text item and %v", test.name, got, structured)
			}
			text, _ := content[0].(map[string]any)["text"].(string)
			for _, part := range []string{store.RefusalSessionRequired, "The call has no session_id.", "This call did not extend a lease.", step["text"].(string), step["tool"].(string)} {
				if !strings.Contains(text, part) {
					t.Fatalf("%s renewal text = %q, want it to hold %q", test.name, text, part)
				}
			}
		}
		if after := records(); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s renewal changed an order or event:\nbefore %+v\nafter  %+v", test.name, before, after)
		}
	}
	// The owner's renewal succeeds and shows in the same records.
	before := records()
	h.mcpOK(ownerToken, "renew_work_order", args(live.ID, live.SessionID))
	after := records()
	if after[0].Order.LeaseExpiresAt.Equal(before[0].Order.LeaseExpiresAt) || len(after[0].Events) != len(before[0].Events)+1 ||
		after[0].Events[len(after[0].Events)-1].Kind != "work_order.lease_renewed" || !reflect.DeepEqual(after[1], before[1]) {
		t.Fatalf("the owner's renewal left %+v, want a new lease and one lease event on the live order alone", after)
	}
}

// assignToConnection assigns an order's task to a Companion connection
// through the command plane.
func (h *forumHarness) assignToConnection(order core.WorkOrder, companionID string) {
	h.t.Helper()
	ctx := store.WithWorkspace(h.system, "alpha")
	if _, err := taskops.New(h.st).SetAssignee(ctx, order.TaskID, "", companionID); err != nil {
		h.t.Fatal(err)
	}
}

// TestMCPCompanionAssignedClaim proves the claim rule of a task assigned to
// a Companion connection over /mcp (component-companions invariant 2;
// component-work-orders invariant 10). The assigned connection claims its
// own task and its get_work_order names the assignee with no assignment
// refusal. Another connection of the same owner is refused, and so is a
// member, the owner included, at a stage the connection allows; at another
// stage the member claims as on an unassigned task. A reassignment to
// another connection refuses the renewal and leaves the lease. The member
// list read agrees, and a Companion credential stays refused on
// list_work_orders and set_assignee. set_assignee takes
// assignee_companion_id, and two IDs or a value that is not a string are
// refused in band with the REST text before any write.
func TestMCPCompanionAssignedClaim(t *testing.T) {
	h := newMCPForumHarness(t)
	other, otherToken := h.createCompanion(h.operator(), "alpha", `{"name":"Second","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	otherID := other["id"].(string)
	claimArgs := func(order core.WorkOrder, session string) map[string]any {
		return map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": session, "client_token": session + "-secret", "agent": "scout", "model": "scout-model", "lease_seconds": 600}
	}

	own := h.queuedOrder(core.StageImplement, "")
	h.assignToConnection(own, h.companionID)
	h.mcpOK(h.companion, "claim_work_order", claimArgs(own, "own"))
	if got := h.order(own.ID); got.State != core.WorkOrderClaimed || got.CompanionID != h.companionID {
		t.Fatalf("own assigned claim = %+v", got)
	}
	contract := h.mcpOK(h.companion, "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": own.ID, "session_id": "own"})
	order := contract["work_order"].(map[string]any)
	if assignee, _ := order["assignee"].(map[string]any); assignee["companion_id"] != h.companionID || order["claimable"] != false || order["claim_refusal_reason"] != nil {
		t.Fatalf("get_work_order order = %v", order)
	}
	if assignee, _ := contract["task"].(map[string]any)["assignee"].(map[string]any); assignee["companion_id"] != h.companionID || assignee["name"] != "Scout" {
		t.Fatalf("get_work_order task assignee = %v", contract["task"].(map[string]any)["assignee"])
	}

	reserved := h.queuedOrder(core.StageImplement, "")
	h.assignToConnection(reserved, otherID)
	if answer := h.mcpCall(h.companion, "claim_work_order", claimArgs(reserved, "sibling")); !answer.isError || !strings.Contains(answer.text, otherID) {
		t.Fatalf("a sibling connection's claim = %+v", answer)
	}
	for name, token := range map[string]string{"owner": h.operator(), "maintainer": h.tokens[core.WorkspaceRoleMaintainer]} {
		h.mcpRefused(token, "claim_work_order", claimArgs(reserved, "member-"+name), "is assigned to "+otherID)
	}
	if got := h.order(reserved.ID); got.State != core.WorkOrderQueued {
		t.Fatalf("a refused claim changed the order: %+v", got)
	}
	outside := h.queuedOrder(core.StageReview, "")
	h.assignToConnection(outside, otherID)
	listed := h.mcpCall(h.tokens[core.WorkspaceRoleMaintainer], "list_work_orders", map[string]any{"workspace_id": "alpha"})
	var orders []core.WorkOrder
	if listed.isError || json.Unmarshal([]byte(listed.text), &orders) != nil {
		t.Fatalf("member list = %+v", listed)
	}
	found := map[string]bool{}
	for _, listedOrder := range orders {
		found[listedOrder.ID] = true
		switch listedOrder.ID {
		case reserved.ID:
			if listedOrder.Claimable || listedOrder.ClaimRefusalReason != "task is assigned to "+otherID+"; only that assignee may claim its work orders" {
				t.Fatalf("reserved order = %+v", listedOrder)
			}
		case outside.ID:
			if !listedOrder.Claimable || listedOrder.ClaimRefusalReason != "" || listedOrder.Assignee == nil || listedOrder.Assignee.CompanionID != otherID {
				t.Fatalf("order outside the connection's stages = %+v", listedOrder)
			}
		}
	}
	if !found[reserved.ID] || !found[outside.ID] {
		t.Fatalf("member list lacks the reserved order (%v) or the order outside the stages (%v)", found[reserved.ID], found[outside.ID])
	}
	h.mcpOK(h.operator(), "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": outside.ID, "session_id": "owner-review", "client_token": "owner-review-secret", "agent": "person", "model": "person-model"})

	// A reassignment to the sibling refuses the assigned connection's renewal.
	h.assignToConnection(own, otherID)
	before := h.order(own.ID)
	h.mcpRefused(h.companion, "renew_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": own.ID, "session_id": "own", "lease_seconds": 900}, "is assigned to "+otherID)
	if got := h.order(own.ID); got.LeaseExpiresAt != before.LeaseExpiresAt {
		t.Fatalf("a refused renewal moved the lease")
	}
	// get_work_order renews the lease while it assembles the contract, and
	// that renewal is judged by the same rule: after the reassignment the
	// connection gets no contract and the lease stays.
	h.mcpRefused(h.companion, "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": own.ID, "session_id": "own"}, "is assigned to "+otherID)
	if got := h.order(own.ID); got.LeaseExpiresAt != before.LeaseExpiresAt {
		t.Fatalf("a refused get_work_order moved the lease")
	}

	// A submitted order is an observation under the existing session rule:
	// after a reassignment the submitting connection still reads its
	// submitted contract, which is never claimable.
	submitted := h.queuedOrder(core.StageImplement, "")
	h.assignToConnection(submitted, h.companionID)
	h.mcpOK(h.companion, "claim_work_order", claimArgs(submitted, "submitted"))
	claimedOrder := h.order(submitted.ID)
	claimedOrder.State, claimedOrder.HeadSHA = core.WorkOrderSubmitted, "0123456789abcdef0123456789abcdef01234567"
	ctx := store.WithWorkspace(h.system, "alpha")
	if _, err := taskops.ExecuteWorkOrder(ctx, h.st, claimedOrder.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return h.st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: claimedOrder, EndedAt: time.Now().UTC()})
	}); err != nil {
		t.Fatal(err)
	}
	h.assignToConnection(submitted, otherID)
	observed := h.mcpOK(h.companion, "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": submitted.ID, "session_id": "submitted"})
	if order := observed["work_order"].(map[string]any); order["state"] != string(core.WorkOrderSubmitted) || order["claimable"] != false ||
		order["assignee"].(map[string]any)["companion_id"] != otherID {
		t.Fatalf("submitted observation after reassignment = %v", order)
	}

	// case: WOL-004
	for _, tool := range []string{"list_work_orders", "set_assignee"} {
		h.mcpRefused(otherToken, tool, map[string]any{"workspace_id": "alpha", "task_id": own.TaskID, "assignee_companion_id": otherID}, errMCPCompanionToolRefused.Error())
	}
	maintainer := h.tokens[core.WorkspaceRoleMaintainer]
	fresh := h.queuedOrder(core.StageImplement, "")
	h.mcpRefused(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, "assignee_user_id": h.users[core.WorkspaceRoleOperator], "assignee_companion_id": otherID}, assigneeAmbiguousReason)
	h.mcpRefused(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, "assignee_companion_id": 7}, "assignee_companion_id must be a string")
	if task, err := h.st.GetTask(store.WithWorkspace(h.system, "alpha"), fresh.TaskID); err != nil || task.Assignee != nil {
		t.Fatalf("a refused set_assignee wrote %+v, %v", task.Assignee, err)
	}
	set := h.mcpOK(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, "assignee_companion_id": otherID})
	if assignee, _ := set["assignee"].(map[string]any); assignee["companion_id"] != otherID || assignee["name"] != "Second" || len(assignee) != 2 {
		t.Fatalf("set_assignee result assignee = %v", set["assignee"])
	}
	// An explicit null is refused on the assigned task, writes nothing, and
	// is never read as a clear.
	eventsBefore, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), fresh.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"assignee_companion_id", "assignee_user_id"} {
		h.mcpRefused(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, key: nil}, key+" must be a string")
	}
	eventsAfter, err := h.st.ListEvents(store.WithWorkspace(h.system, "alpha"), fresh.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task, err := h.st.GetTask(store.WithWorkspace(h.system, "alpha"), fresh.TaskID); err != nil || task.Assignee.AssigneeID() != otherID || len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("a refused null changed the task: %+v events %d -> %d err=%v", task.Assignee, len(eventsBefore), len(eventsAfter), err)
	}
	cleared := h.mcpOK(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID})
	if _, has := cleared["assignee"]; has {
		t.Fatalf("a clear kept the assignee: %v", cleared["assignee"])
	}
	h.mcpOK(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, "assignee_companion_id": otherID})
	if cleared = h.mcpOK(maintainer, "set_assignee", map[string]any{"workspace_id": "alpha", "task_id": fresh.TaskID, "assignee_user_id": "", "assignee_companion_id": " "}); cleared["assignee"] != nil {
		t.Fatalf("an empty string did not clear: %v", cleared["assignee"])
	}
}
