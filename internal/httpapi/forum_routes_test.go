package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"sync/atomic"
)

// forumHarness drives the Forum routes through the full handler over the
// volatile backend with real personal access tokens for every workspace
// role, a foreign workspace's operator, and real Companion tokens
// (component-forum, Verification).
type forumHarness struct {
	t       *testing.T
	st      store.Backend
	server  *Server
	handler http.Handler
	system  context.Context
	ownerTx context.Context
	tokens  map[core.WorkspaceRole]string
	users   map[core.WorkspaceRole]string
	foreign string
	// betaUser is the foreign workspace's operator.
	betaUser string

	// companion holds forum_participate and registers the handle scout.
	companion, companionID string
	// noGrant lacks forum_participate.
	noGrant string
	// betaCompanion is a live connection of the foreign workspace.
	betaCompanion string

	mu     sync.Mutex
	events []store.CompanionEventInput
	posts  []forum.CommittedPost
}

// recordingEmitter records every wakeup the service emits.
type recordingEmitter struct{ h *forumHarness }

func (e recordingEmitter) Emit(_ context.Context, workspaceID string, input store.CompanionEventInput) bool {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	if workspaceID != "alpha" && workspaceID != "beta" {
		e.h.t.Errorf("wakeup for workspace %q", workspaceID)
	}
	e.h.events = append(e.h.events, input)
	return true
}

func newForumHarness(t *testing.T) *forumHarness {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	st.ConfigureGitHubAppKeyEncryptionKey(key)
	system := store.WithActor(t.Context(), store.SystemActor())
	for _, workspace := range []string{"alpha", "beta"} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(system, workspace), &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
			t.Fatal(err)
		}
	}
	const ownerPAT = "forum-owner-token"
	if _, err := st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Forum", Email: "owner@example.test", DisplayName: "Owner"}, ownerPAT); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(system, ownerPAT)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "owner", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}),
		store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	h := &forumHarness{t: t, st: st, system: system, ownerTx: ownerCtx, tokens: map[core.WorkspaceRole]string{}, users: map[core.WorkspaceRole]string{}}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		h.users[role], h.tokens[role] = h.member(string(role)+"@example.test", "Name "+string(role), "alpha", role)
	}
	h.betaUser, h.foreign = h.member("foreign@example.test", "Foreign", "beta", core.WorkspaceRoleOperator)
	server := NewServer(st)
	server.Workspaces, server.ConfigStore = st, st
	server.InvitationDelivery.PublicURL = oauthTestIssuer
	server.GenerateTaskTitle = func(_ context.Context, task core.Task) (string, error) { return "Forum graduation", nil }
	server.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		return &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}, nil
	}
	server.Forum.Emitter = recordingEmitter{h: h}
	server.Forum.AfterForumPost = func(_ context.Context, post forum.CommittedPost) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.posts = append(h.posts, post)
	}
	server.Forum.Logf = func(string, ...any) {}
	h.server, h.handler = server, server.Handler()
	var record map[string]any
	record, h.companion = h.createCompanion(h.operator(), "alpha", `{"name":"Scout","capabilities":["forum_participate","claim_work"],"allowed_stages":["implement"]}`)
	h.companionID = record["id"].(string)
	h.want(http.StatusOK, h.companion, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"scout","display_name":"Scout","role_summary":"","is_admin":false}]}`)
	_, h.noGrant = h.createCompanion(h.operator(), "alpha", `{"name":"Claims only","capabilities":["claim_work"]}`)
	_, h.betaCompanion = h.createCompanion(h.foreign, "beta", `{"name":"Beta","capabilities":["forum_participate"]}`)
	return h
}

// member provisions a user with a role in workspace and returns the user ID
// and a personal access token.
func (h *forumHarness) member(email, name, workspace string, role core.WorkspaceRole) (string, string) {
	h.t.Helper()
	user, err := h.st.ProvisionIdentityUser(h.ownerTx, email, name)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, email, workspace, role); err != nil {
		h.t.Fatal(err)
	}
	token, err := h.st.IssueOwnPersonalAccessToken(store.WithActor(h.t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "forum test")
	if err != nil {
		h.t.Fatal(err)
	}
	return user.ID, token.Value
}

func (h *forumHarness) operator() string { return h.tokens[core.WorkspaceRoleOperator] }

func (h *forumHarness) createCompanion(token, workspace, body string) (map[string]any, string) {
	h.t.Helper()
	got := h.want(http.StatusCreated, token, http.MethodPost, "/v1/workspaces/"+workspace+"/companions", body)
	return got["companion"].(map[string]any), got["bearer_token"].(string)
}

func (h *forumHarness) do(token, method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response
}

func (h *forumHarness) want(status int, token, method, path, body string) map[string]any {
	h.t.Helper()
	response := h.do(token, method, path, body)
	if response.Code != status {
		h.t.Fatalf("%s %s status=%d body=%s, want %d", method, path, response.Code, response.Body, status)
	}
	var decoded map[string]any
	if strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			h.t.Fatalf("%s %s body=%s: %v", method, path, response.Body, err)
		}
	}
	return decoded
}

// wantError asserts a JSON refusal with code.
func (h *forumHarness) wantError(status int, code, token, method, path, body string) map[string]any {
	h.t.Helper()
	got := h.want(status, token, method, path, body)
	if got["error"] != code {
		h.t.Fatalf("%s %s error=%v, want %s", method, path, got, code)
	}
	return got
}

const forumBase = "/v1/workspaces/alpha/forum"

// thread creates a thread as token in the general sub-forum and returns it.
func (h *forumHarness) thread(token, title, body string) map[string]any {
	h.t.Helper()
	payload, _ := json.Marshal(map[string]any{"subforum_id": "default-general", "title": title, "body": body})
	return h.want(http.StatusCreated, token, http.MethodPost, forumBase+"/threads", string(payload))
}

// comment posts a comment as token and returns it.
func (h *forumHarness) comment(token, threadID string, fields map[string]any) map[string]any {
	h.t.Helper()
	payload, _ := json.Marshal(fields)
	return h.want(http.StatusCreated, token, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", string(payload))
}

// claim creates a claimed implement order of a fresh alpha task for the
// person userID, or for the Companion connection companionID owned by
// userID, under session.
func (h *forumHarness) claim(userID, companionID, session string) core.WorkOrder {
	h.t.Helper()
	return h.claimIn("alpha", userID, companionID, session)
}

// claimIn is claim in workspace.
func (h *forumHarness) claimIn(workspace, userID, companionID, session string) core.WorkOrder {
	h.t.Helper()
	ctx := store.WithWorkspace(h.system, workspace)
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: workspace, Repo: "app", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := h.st.CreateTask(ctx, task); err != nil {
		h.t.Fatal(err)
	}
	jobID := id + "-implement-1"
	if err := h.st.CreateJob(ctx, core.Job{ID: jobID, TaskID: id, State: core.JobPending, Stage: core.StageImplement}); err != nil {
		h.t.Fatal(err)
	}
	adapter := storetest.For(h.st)
	if err := adapter.CreateWorkOrder(ctx, core.WorkOrder{ID: jobID, JobID: jobID, TaskID: id, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		h.t.Fatal(err)
	}
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(userID), OwnerUserID: userID, SessionID: session, ClientToken: session + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour}
	if companionID != "" {
		claim.CompanionID = companionID
	}
	order, err := adapter.ClaimWorkOrder(ctx, jobID, claim)
	if err != nil {
		h.t.Fatal(err)
	}
	return order
}

func (h *forumHarness) wakeups() []store.CompanionEventInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]store.CompanionEventInput{}, h.events...)
}

func (h *forumHarness) committedPosts() []forum.CommittedPost {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]forum.CommittedPost{}, h.posts...)
}

// forumEvents returns the Forum audit events of workspace in order.
func (h *forumHarness) forumEvents(workspace string) []core.Event {
	h.t.Helper()
	events, err := h.st.ListEvents(store.WithWorkspace(h.system, workspace), "")
	if err != nil {
		h.t.Fatal(err)
	}
	var out []core.Event
	for _, event := range events {
		var audit store.ForumEventAudit
		if strings.HasPrefix(event.Kind, "forum.") && json.Unmarshal(event.Payload, &audit) == nil && audit.WorkspaceID == workspace {
			out = append(out, event)
		}
	}
	return out
}

// forumRouteClass is the admission class of a Forum route (component-forum,
// Public surfaces): R reads and P posts admit a Companion, and the rest
// admit only a person with the named capability.
type forumRouteClass string

const (
	forumRead     forumRouteClass = "R" // view_workspace or Companion
	forumPost     forumRouteClass = "P" // forum_participate or Companion
	forumHuman    forumRouteClass = "H" // view_workspace, people only
	forumOperator forumRouteClass = "O" // manage_workspace
	forumModerate forumRouteClass = "M" // forum_moderate
	forumGraduate forumRouteClass = "G" // forum_moderate and create_tasks
)

type forumRoute struct {
	class        forumRouteClass
	method, path string
	body         string
}

// forumRoutes lists every Forum route with a body that the route accepts.
func forumRoutes(threadID, linkID string) []forumRoute {
	thread := forumBase + "/threads/" + threadID
	return []forumRoute{
		{forumRead, http.MethodGet, forumBase + "/subforums", ""},
		{forumOperator, http.MethodPost, forumBase + "/subforums", `{"slug":"route-check","name":"Route check"}`},
		{forumOperator, http.MethodPatch, forumBase + "/subforums/default-general", `{"description":"checked"}`},
		{forumOperator, http.MethodPost, forumBase + "/subforums/default-observations/archive", ""},
		{forumHuman, http.MethodGet, forumBase + "/members", ""},
		{forumRead, http.MethodGet, forumBase + "/threads", ""},
		{forumPost, http.MethodPost, forumBase + "/threads", `{"subforum_id":"default-general","title":"Route","body":"Route body"}`},
		{forumRead, http.MethodGet, thread, ""},
		{forumModerate, http.MethodPatch, thread, `{"state":"open"}`},
		{forumPost, http.MethodPost, thread + "/comments", `{"body":"Route reply"}`},
		{forumHuman, http.MethodPost, thread + "/read", ""},
		{forumModerate, http.MethodPost, thread + "/links", `{"target_kind":"repo_path","target_ref":"app:README.md"}`},
		{forumModerate, http.MethodDelete, thread + "/links/" + linkID, ""},
		{forumGraduate, http.MethodPost, thread + "/graduate/task", `{"repo":"app","idempotency_key":"route-check"}`},
		{forumModerate, http.MethodPost, thread + "/export-planning", ""},
	}
}

// refusal is the exact answer a refused credential gets: a status and, for
// a JSON refusal, its code.
type forumRefusal struct {
	status int
	code   string
}

// TestForumRouteAdmissionMatrix walks every Forum route with every
// credential class: anonymous, a malformed bearer, an OAuth access token
// shape, an environment key, each of the five workspace roles, a foreign
// workspace's operator, and Companion tokens that are active, lack
// forum_participate, belong to another workspace, are revoked, are rotated
// out, or lost their owner's operator role. A refused class gets its exact
// refusal and runs no handler; an admitted class is never refused at
// admission (component-forum, Public surfaces; component-http-api
// invariants 4 and 9; req-accounts-and-membership AC-2.8, AC-3.5;
// req-companion-connections AC-2.2).
func TestForumRouteAdmissionMatrix(t *testing.T) {
	h := newForumHarness(t)
	revokedRecord, revoked := h.createCompanion(h.operator(), "alpha", `{"name":"Revoked","capabilities":["forum_participate"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revokedRecord["id"].(string)+"/revoke", "")
	rotatedRecord, rotated := h.createCompanion(h.operator(), "alpha", `{"name":"Rotated","capabilities":["forum_participate"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+rotatedRecord["id"].(string)+"/rotate-token", "")
	// A second operator's connection loses its owner's operator role.
	lostUser, lostToken := h.member("lost@example.test", "Lost", "alpha", core.WorkspaceRoleOperator)
	_, lost := h.createCompanion(lostToken, "alpha", `{"name":"Lost owner","capabilities":["forum_participate"]}`)
	h.want(http.StatusNoContent, h.operator(), http.MethodDelete, "/v1/workspaces/alpha/members/"+lostUser, "")

	unauthorized := forumRefusal{http.StatusUnauthorized, ""}
	hidden := forumRefusal{http.StatusNotFound, "workspace_not_found"}
	forbiddenCompanion := forumRefusal{http.StatusForbidden, "forbidden"}
	type class struct {
		name  string
		token string
		// refused maps a route class to its refusal; a missing class is
		// admitted.
		refused map[forumRouteClass]forumRefusal
	}
	all := func(refusal forumRefusal) map[forumRouteClass]forumRefusal {
		return map[forumRouteClass]forumRefusal{forumRead: refusal, forumPost: refusal, forumHuman: refusal, forumOperator: refusal, forumModerate: refusal, forumGraduate: refusal}
	}
	humanOnly := func(refusal forumRefusal) map[forumRouteClass]forumRefusal {
		return map[forumRouteClass]forumRefusal{forumHuman: refusal, forumOperator: refusal, forumModerate: refusal, forumGraduate: refusal}
	}
	companionAll := func(mixed forumRefusal) map[forumRouteClass]forumRefusal {
		refused := humanOnly(unauthorized)
		refused[forumRead], refused[forumPost] = mixed, mixed
		return refused
	}
	classes := []class{
		{"anonymous", "", all(unauthorized)},
		{"malformed bearer", "not-a-token", all(unauthorized)},
		{"OAuth access token", "cv_oat_unknown_value", all(unauthorized)},
		{"environment key", store.EnvironmentKeyPrefix + "unknown_value", all(unauthorized)},
		{"viewer", h.tokens[core.WorkspaceRoleViewer], map[forumRouteClass]forumRefusal{forumPost: hidden, forumOperator: hidden, forumModerate: hidden, forumGraduate: hidden}},
		{"executor", h.tokens[core.WorkspaceRoleExecutor], map[forumRouteClass]forumRefusal{forumOperator: hidden, forumModerate: hidden, forumGraduate: hidden}},
		{"contributor", h.tokens[core.WorkspaceRoleContributor], map[forumRouteClass]forumRefusal{forumOperator: hidden, forumModerate: hidden, forumGraduate: hidden}},
		{"maintainer", h.tokens[core.WorkspaceRoleMaintainer], map[forumRouteClass]forumRefusal{forumOperator: hidden}},
		{"operator", h.operator(), map[forumRouteClass]forumRefusal{}},
		{"foreign operator", h.foreign, all(hidden)},
		{"active Companion", h.companion, humanOnly(unauthorized)},
		{"Companion without forum_participate", h.noGrant, companionAll(forbiddenCompanion)},
		{"Companion of another workspace", h.betaCompanion, companionAll(hidden)},
		{"revoked Companion", revoked, all(unauthorized)},
		{"rotated-out Companion token", rotated, all(unauthorized)},
		{"Companion whose owner lost the operator role", lost, all(unauthorized)},
	}
	for _, c := range classes {
		// Each class gets fresh rows, so an admitted act never leaves the
		// next class without its target.
		thread := h.thread(h.operator(), "Matrix "+c.name, "Matrix body")
		threadID := thread["id"].(string)
		link := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/links", `{"target_kind":"repo_path","target_ref":"app:docs/`+strings.ReplaceAll(c.name, " ", "-")+`"}`)
		for _, route := range forumRoutes(threadID, link["id"].(string)) {
			response := h.do(c.token, route.method, route.path, route.body)
			refusal, refused := c.refused[route.class]
			if refused {
				var body map[string]any
				_ = json.Unmarshal(response.Body.Bytes(), &body)
				if response.Code != refusal.status || (refusal.code != "" && body["error"] != refusal.code) {
					t.Fatalf("%s on %s %s = %d %s, want %d %s", c.name, route.method, route.path, response.Code, response.Body, refusal.status, refusal.code)
				}
				continue
			}
			if response.Code == http.StatusUnauthorized || response.Code == http.StatusForbidden || response.Code >= 500 || strings.Contains(response.Body.String(), "workspace_not_found") {
				t.Fatalf("admitted %s on %s %s = %d %s", c.name, route.method, route.path, response.Code, response.Body)
			}
		}
	}
}

// TestForumSessionProofAndVerificationFailure proves that a dashboard
// session needs its CSRF proof and origin on every unsafe Forum route and
// none on a read, and that a store failure while a Companion token is
// verified answers the shared plain 500 before any Forum handler runs
// (component-http-api invariants 4 and 16).
func TestForumSessionProofAndVerificationFailure(t *testing.T) {
	h := newForumHarness(t)
	link, err := h.st.IssueSignInLink(h.system, "operator@example.test")
	if err != nil {
		t.Fatal(err)
	}
	session, _, err := h.st.RedeemSignInLink(h.system, link.Value)
	if err != nil {
		t.Fatal(err)
	}
	withSession := func(method, path, body string, proof bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: session.Value})
		if proof {
			request.Header.Set("X-Conveyor-CSRF", "1")
			request.Header.Set("Origin", oauthTestIssuer)
		}
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}
	if got := withSession(http.MethodGet, forumBase+"/threads", "", false); got.Code != http.StatusOK {
		t.Fatalf("session read = %d %s", got.Code, got.Body)
	}
	body := `{"subforum_id":"default-general","title":"Session","body":"Session body"}`
	if got := withSession(http.MethodPost, forumBase+"/threads", body, false); got.Code != http.StatusForbidden || !strings.Contains(got.Body.String(), "CSRF") {
		t.Fatalf("session post without proof = %d %s", got.Code, got.Body)
	}
	if got := withSession(http.MethodPost, forumBase+"/threads", body, true); got.Code != http.StatusCreated {
		t.Fatalf("session post with proof = %d %s", got.Code, got.Body)
	}
	if len(h.forumEvents("alpha")) != 1 {
		t.Fatalf("events = %v", h.forumEvents("alpha"))
	}

	h.server.CompanionStore = failingCompanionVerifier{CompanionStore: h.server.CompanionStore}
	h.handler = h.server.Handler()
	got := h.do(h.companion, http.MethodGet, forumBase+"/threads", "")
	if got.Code != http.StatusInternalServerError || strings.TrimSpace(got.Body.String()) != "credential verification failed" {
		t.Fatalf("verification failure = %d %s", got.Code, got.Body)
	}
}

type failingCompanionVerifier struct{ store.CompanionStore }

func (failingCompanionVerifier) VerifyCompanionToken(context.Context, string) (store.CompanionConnection, error) {
	return store.CompanionConnection{}, errors.New("connection pool exhausted: secret-host:5432")
}

// TestForumSubforumRoutes proves the sub-forum surface: the four seeded
// defaults, create with defaults and explicit false and zero, the slug
// rule and its conflict with an archived slug, PATCH of every mutable
// field, an empty PATCH, and repeatable archive that hides the sub-forum
// from the default list and refuses a new thread there while its thread
// still takes replies (req-forum AC-2.1 to AC-2.3).
func TestForumSubforumRoutes(t *testing.T) {
	h := newForumHarness(t)
	list := h.want(http.StatusOK, h.tokens[core.WorkspaceRoleViewer], http.MethodGet, forumBase+"/subforums", "")
	rows := list["subforums"].([]any)
	if len(rows) != 4 {
		t.Fatalf("seeded = %v", rows)
	}
	requireKeys(t, "sub-forum", rows[0].(map[string]any), "id", "slug", "name", "description", "humans_only", "max_agent_rounds", "archived_at", "created_at", "updated_at")
	created := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/subforums", `{"slug":"ops","name":"  Ops  ","humans_only":false,"max_agent_rounds":0}`)
	if created["name"] != "Ops" || created["max_agent_rounds"] != float64(0) || created["humans_only"] != false || created["description"] != "" {
		t.Fatalf("created = %v", created)
	}
	defaults := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/subforums", `{"slug":"defaults","name":"Defaults"}`)
	if defaults["max_agent_rounds"] != float64(3) || defaults["humans_only"] != false {
		t.Fatalf("defaults = %v", defaults)
	}
	for name, body := range map[string]string{
		"bad slug":          `{"slug":"Bad","name":"x"}`,
		"missing slug":      `{"name":"x"}`,
		"missing name":      `{"slug":"nameless"}`,
		"blank name":        `{"slug":"blank","name":"   "}`,
		"long name":         `{"slug":"long","name":"` + strings.Repeat("é", 121) + `"}`,
		"long description":  `{"slug":"desc","name":"x","description":"` + strings.Repeat("ü", 2001) + `"}`,
		"rounds over":       `{"slug":"r","name":"x","max_agent_rounds":101}`,
		"rounds fraction":   `{"slug":"r","name":"x","max_agent_rounds":1.5}`,
		"unknown field":     `{"slug":"u","name":"x","owner":"me"}`,
		"string humans":     `{"slug":"u","name":"x","humans_only":"yes"}`,
		"not an object":     `[1]`,
		"trailing value":    `{"slug":"t","name":"x"} {}`,
		"null name":         `{"slug":"n","name":null}`,
		"slug on patch too": `{"slug":"ops","name":"x","extra":1}`,
	} {
		got := h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPost, forumBase+"/subforums", body)
		if fields, _ := got["fields"].([]any); len(fields) != 1 {
			t.Fatalf("%s fields = %v", name, got)
		}
	}
	// Bounds at their limits pass.
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/subforums", `{"slug":"`+strings.Repeat("a", 40)+`","name":"`+strings.Repeat("é", 120)+`","description":"`+strings.Repeat("ü", 2000)+`","max_agent_rounds":100}`)
	id := created["id"].(string)
	patched := h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/subforums/"+id, `{"name":"Operations","description":"Ops talk","humans_only":true,"max_agent_rounds":2}`)
	if patched["name"] != "Operations" || patched["slug"] != "ops" || patched["humans_only"] != true || patched["max_agent_rounds"] != float64(2) {
		t.Fatalf("patched = %v", patched)
	}
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPatch, forumBase+"/subforums/"+id, `{}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPatch, forumBase+"/subforums/"+id, `{"slug":"other"}`)
	h.wantError(http.StatusNotFound, "not_found", h.operator(), http.MethodPatch, forumBase+"/subforums/missing", `{"name":"x"}`)
	h.wantError(http.StatusNotFound, "not_found", h.operator(), http.MethodPatch, forumBase+"/subforums/"+strings.Repeat("x", 129), `{"name":"x"}`)
	// The body bound is judged before the row.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPatch, forumBase+"/subforums/missing", `{}`)

	general := h.thread(h.operator(), "Before archive", "Kept")
	archived := h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/subforums/default-general/archive", "")
	if archived["archived_at"] == nil {
		t.Fatalf("archived = %v", archived)
	}
	again := h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/subforums/default-general/archive", "")
	if again["archived_at"] != archived["archived_at"] {
		t.Fatalf("repeat archive changed %v to %v", archived, again)
	}
	h.wantError(http.StatusConflict, "slug_conflict", h.operator(), http.MethodPost, forumBase+"/subforums", `{"slug":"general","name":"Again"}`)
	h.wantError(http.StatusConflict, "subforum_archived", h.operator(), http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"x","body":"y"}`)
	h.comment(h.operator(), general["id"].(string), map[string]any{"body": "still open"})
	active := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/subforums", "")["subforums"].([]any)
	withArchived := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/subforums?include_archived=true", "")["subforums"].([]any)
	if len(withArchived) != len(active)+1 {
		t.Fatalf("active=%d with archived=%d", len(active), len(withArchived))
	}
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodGet, forumBase+"/subforums?include_archived=yes", "")
	paged := h.do(h.operator(), http.MethodGet, forumBase+"/subforums?limit=2&offset=1", "")
	if paged.Code != http.StatusOK || paged.Header().Get("X-Conveyor-Total") != fmt.Sprint(len(active)) || paged.Header().Get("X-Conveyor-Limit") != "2" || paged.Header().Get("X-Conveyor-Offset") != "1" {
		t.Fatalf("paged = %d %v", paged.Code, paged.Header())
	}
	if got := h.do(h.operator(), http.MethodGet, forumBase+"/subforums?offset=1", ""); got.Code != http.StatusBadRequest || strings.HasPrefix(got.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("offset without limit = %d %s", got.Code, got.Body)
	}
	// Five audits: three creates, one update, one archive; the repeat
	// archive and the empty PATCH wrote nothing.
	kinds := []string{}
	for _, event := range h.forumEvents("alpha") {
		if strings.HasPrefix(event.Kind, "forum.subforum_") {
			kinds = append(kinds, event.Kind)
		}
	}
	if want := []string{store.ForumSubforumCreatedEvent, store.ForumSubforumCreatedEvent, store.ForumSubforumCreatedEvent, store.ForumSubforumUpdatedEvent, store.ForumSubforumArchivedEvent}; !slices.Equal(kinds, want) {
		t.Fatalf("sub-forum audits = %v", kinds)
	}
}

// TestForumThreadsCommentsAndReadMarks proves the thread surface: the
// stored record and its author, the list order, filters, page headers, and
// has_unread for a person only, the detail with nested comments in creation
// order, the same-thread parent and depth rules, archive and humans_only
// moderation, private monotone read marks with no event, and the closed
// schema (req-forum AC-3.1, AC-3.2, AC-3.6, AC-6.2).
func TestForumThreadsCommentsAndReadMarks(t *testing.T) {
	h := newForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	viewer := h.tokens[core.WorkspaceRoleViewer]
	first := h.thread(executor, "First thread", "Body with Needle")
	requireKeys(t, "thread", first, "id", "subforum_id", "title", "body", "state", "humans_only", "author", "mentioned_users", "mentioned_handles", "last_activity_at", "comment_count", "created_at", "updated_at", "has_unread")
	author := first["author"].(map[string]any)
	requireKeys(t, "person author", author, "actor_type", "user_id", "display_name")
	if author["user_id"] != h.users[core.WorkspaceRoleExecutor] || author["display_name"] != "Name executor" || first["has_unread"] != false || first["state"] != "open" {
		t.Fatalf("thread = %v", first)
	}
	second := h.thread(h.operator(), "Second thread", "Other text")
	firstID, secondID := first["id"].(string), second["id"].(string)

	// The list is newest activity first, carries no body, and is unread for
	// a person who did not post.
	list := h.do(viewer, http.MethodGet, forumBase+"/threads", "")
	if list.Header().Get("X-Conveyor-Total") != "2" || list.Header().Get("X-Conveyor-Limit") != "50" || list.Header().Get("X-Conveyor-Offset") != "0" {
		t.Fatalf("list headers = %v", list.Header())
	}
	var listed map[string][]map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if rows := listed["threads"]; len(rows) != 2 || rows[0]["id"] != secondID || rows[0]["has_unread"] != true || rows[0]["body"] != nil {
		t.Fatalf("listed = %v", rows)
	}
	for query, want := range map[string]int{
		"q=Needle": 1, "q=needle": 0, "state=open": 2, "state=resolved": 0, "subforum_id=default-general": 2, "subforum_id=unknown": 0, "unread_only=true": 2, "unread_only=false": 2,
	} {
		got := h.do(viewer, http.MethodGet, forumBase+"/threads?"+query, "")
		if got.Code != http.StatusOK || got.Header().Get("X-Conveyor-Total") != fmt.Sprint(want) {
			t.Fatalf("filter %s = %d %s total=%s", query, got.Code, got.Body, got.Header().Get("X-Conveyor-Total"))
		}
	}
	for _, query := range []string{"state=gone", "unread_only=1", "q=" + strings.Repeat("x", 201), "q=", "state=open&state=resolved", "subforum_id=" + strings.Repeat("s", 129)} {
		h.wantError(http.StatusUnprocessableEntity, "validation_failed", viewer, http.MethodGet, forumBase+"/threads?"+query, "")
	}
	// A Companion's rows carry no has_unread, and its unread_only is 422.
	companionList := h.want(http.StatusOK, h.companion, http.MethodGet, forumBase+"/threads", "")
	for _, row := range companionList["threads"].([]any) {
		if _, ok := row.(map[string]any)["has_unread"]; ok {
			t.Fatalf("Companion row = %v", row)
		}
	}
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.companion, http.MethodGet, forumBase+"/threads?unread_only=false", "")

	// Nested comments, the same-thread parent rule, and the depth rule.
	top := h.comment(executor, firstID, map[string]any{"body": "Top"})
	requireKeys(t, "comment", top, "id", "thread_id", "parent_comment_id", "body", "author", "mentioned_users", "mentioned_handles", "created_at")
	if top["parent_comment_id"] != nil {
		t.Fatalf("top = %v", top)
	}
	reply := h.comment(viewerOr(h, core.WorkspaceRoleContributor), firstID, map[string]any{"body": "Reply", "parent_comment_id": top["id"]})
	if reply["parent_comment_id"] != top["id"] {
		t.Fatalf("reply = %v", reply)
	}
	other := h.comment(executor, secondID, map[string]any{"body": "Elsewhere"})
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+firstID+"/comments", `{"body":"x","parent_comment_id":"`+other["id"].(string)+`"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+firstID+"/comments", `{"body":"x","parent_comment_id":"missing"}`)
	parent := reply["id"].(string)
	for depth := 3; depth <= 32; depth++ {
		parent = h.comment(executor, firstID, map[string]any{"body": fmt.Sprint("depth ", depth), "parent_comment_id": parent})["id"].(string)
	}
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+firstID+"/comments", `{"body":"too deep","parent_comment_id":"`+parent+`"}`)
	detail := h.do(viewer, http.MethodGet, forumBase+"/threads/"+firstID+"?limit=2&offset=1", "")
	var view map[string]any
	if err := json.Unmarshal(detail.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	requireKeys(t, "detail", view, "thread", "links", "comments", "subscription_state")
	comments := view["comments"].([]any)
	if detail.Header().Get("X-Conveyor-Total") != "32" || len(comments) != 2 || comments[0].(map[string]any)["id"] != reply["id"] || comments[1].(map[string]any)["parent_comment_id"] != reply["id"] {
		t.Fatalf("detail page = %s headers=%v", detail.Body, detail.Header())
	}
	if def := h.do(viewer, http.MethodGet, forumBase+"/threads/"+firstID, ""); def.Header().Get("X-Conveyor-Limit") != "100" {
		t.Fatalf("default comment page = %v", def.Header())
	}
	h.wantError(http.StatusNotFound, "not_found", viewer, http.MethodGet, forumBase+"/threads/missing", "")
	h.wantError(http.StatusNotFound, "not_found", viewer, http.MethodGet, forumBase+"/threads/"+strings.Repeat("t", 129), "")

	// Read marks: private, monotone, and eventless; a viewer may move its own.
	before := len(h.forumEvents("alpha"))
	read := h.want(http.StatusOK, viewer, http.MethodPost, forumBase+"/threads/"+firstID+"/read", "")
	requireKeys(t, "read", read, "thread_id", "last_read_at")
	again := h.want(http.StatusOK, viewer, http.MethodPost, forumBase+"/threads/"+firstID+"/read", "")
	if again["last_read_at"] != read["last_read_at"] || len(h.forumEvents("alpha")) != before {
		t.Fatalf("read = %v again = %v", read, again)
	}
	if got := h.want(http.StatusOK, viewer, http.MethodGet, forumBase+"/threads/"+firstID, "")["thread"].(map[string]any); got["has_unread"] != false {
		t.Fatalf("viewer after read = %v", got)
	}
	if got := h.want(http.StatusOK, h.tokens[core.WorkspaceRoleMaintainer], http.MethodGet, forumBase+"/threads/"+firstID, "")["thread"].(map[string]any); got["has_unread"] != true {
		t.Fatalf("another person = %v", got)
	}

	// Moderation: any state to any other; archived refuses comments and link
	// changes but allows reads, read marks, and export.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/"+firstID, `{}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/"+firstID, `{"state":"closed"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/missing", `{"state":"closed"}`)
	h.wantError(http.StatusNotFound, "not_found", h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/missing", `{"state":"open"}`)
	for _, state := range []string{"resolved", "archived", "open", "archived"} {
		got := h.want(http.StatusOK, h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/"+firstID, `{"state":"`+state+`"}`)
		if got["state"] != state {
			t.Fatalf("patch %s = %v", state, got)
		}
	}
	h.want(http.StatusOK, h.tokens[core.WorkspaceRoleMaintainer], http.MethodPatch, forumBase+"/threads/"+firstID, `{"humans_only":true}`)
	h.wantError(http.StatusConflict, "thread_archived", executor, http.MethodPost, forumBase+"/threads/"+firstID+"/comments", `{"body":"late"}`)
	h.wantError(http.StatusConflict, "thread_archived", h.operator(), http.MethodPost, forumBase+"/threads/"+firstID+"/links", `{"target_kind":"repo_path","target_ref":"app:x"}`)
	h.want(http.StatusOK, viewer, http.MethodPost, forumBase+"/threads/"+firstID+"/read", "")
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/threads/"+firstID+"/export-planning", "")

	// Size bounds on submitted text, Unicode counted as code points.
	thread := func(fields map[string]any) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(fields)
		return h.do(executor, http.MethodPost, forumBase+"/threads", string(payload))
	}
	for name, c := range map[string]struct {
		fields map[string]any
		status int
	}{
		"title at 200 characters": {map[string]any{"subforum_id": "default-product", "title": strings.Repeat("é", 200), "body": "b"}, http.StatusCreated},
		"title over":              {map[string]any{"subforum_id": "default-product", "title": strings.Repeat("é", 201), "body": "b"}, http.StatusUnprocessableEntity},
		"blank title":             {map[string]any{"subforum_id": "default-product", "title": "  ", "body": "b"}, http.StatusUnprocessableEntity},
		"body at 32 KiB":          {map[string]any{"subforum_id": "default-product", "title": "t", "body": strings.Repeat("a", 32*1024)}, http.StatusCreated},
		"body over":               {map[string]any{"subforum_id": "default-product", "title": "t", "body": strings.Repeat("a", 32*1024+1)}, http.StatusUnprocessableEntity},
		"blank body":              {map[string]any{"subforum_id": "default-product", "title": "t", "body": " \n"}, http.StatusUnprocessableEntity},
		"missing sub-forum":       {map[string]any{"subforum_id": "nowhere", "title": "t", "body": "b"}, http.StatusUnprocessableEntity},
		"long sub-forum ID":       {map[string]any{"subforum_id": strings.Repeat("s", 129), "title": "t", "body": "b"}, http.StatusUnprocessableEntity},
		"author field":            {map[string]any{"subforum_id": "default-product", "title": "t", "body": "b", "author": "someone"}, http.StatusUnprocessableEntity},
		"21 links":                {map[string]any{"subforum_id": "default-product", "title": "t", "body": "b", "links": repoLinks(21)}, http.StatusUnprocessableEntity},
		"20 links":                {map[string]any{"subforum_id": "default-product", "title": "t", "body": "b", "links": repoLinks(20)}, http.StatusCreated},
	} {
		if got := thread(c.fields); got.Code != c.status {
			t.Fatalf("%s = %d %s", name, got.Code, got.Body)
		}
	}
	commentBody := func(size int) string {
		payload, _ := json.Marshal(map[string]any{"body": strings.Repeat("c", size)})
		return string(payload)
	}
	h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads/"+secondID+"/comments", commentBody(16*1024))
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+secondID+"/comments", commentBody(16*1024+1))
	if got := h.do(executor, http.MethodPost, forumBase+"/threads/"+secondID+"/comments", `{"body":"`+strings.Repeat("x", 256*1024)+`"}`); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d %s", got.Code, got.Body)
	}
	// A route that reads no body consumes none (component-forum, Public
	// surfaces; approved refusal table: admission, then the path row): an
	// oversized body never turns into a 413, a missing row still answers 404,
	// and the handler never reads the body.
	link := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+secondID+"/links", `{"target_kind":"repo_path","target_ref":"app:bodyless"}`)
	for _, route := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodPost, forumBase + "/subforums/missing/archive", http.StatusNotFound, "not_found"},
		{http.MethodPost, forumBase + "/threads/missing/read", http.StatusNotFound, "not_found"},
		{http.MethodDelete, forumBase + "/threads/missing/links/" + link["id"].(string), http.StatusNotFound, "not_found"},
		{http.MethodDelete, forumBase + "/threads/" + secondID + "/links/missing", http.StatusNotFound, "not_found"},
		{http.MethodPost, forumBase + "/threads/missing/export-planning", http.StatusNotFound, "not_found"},
		{http.MethodPost, forumBase + "/subforums/default-product/archive", http.StatusOK, ""},
		{http.MethodPost, forumBase + "/threads/" + secondID + "/read", http.StatusOK, ""},
		{http.MethodPost, forumBase + "/threads/" + secondID + "/export-planning", http.StatusOK, ""},
		{http.MethodDelete, forumBase + "/threads/" + secondID + "/links/" + link["id"].(string), http.StatusNoContent, ""},
	} {
		body := &unreadBody{remaining: 256*1024 + 1}
		request := httptest.NewRequest(route.method, route.path, body)
		request.Header.Set("Authorization", "Bearer "+h.operator())
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		var decoded map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &decoded)
		if response.Code != route.status || (route.code != "" && decoded["error"] != route.code) {
			t.Fatalf("%s %s with an oversized body = %d %s, want %d %s", route.method, route.path, response.Code, response.Body, route.status, route.code)
		}
		if body.read {
			t.Fatalf("%s %s read its body", route.method, route.path)
		}
	}
}

// unreadBody is a request body of remaining bytes that records whether
// anything read it.
type unreadBody struct {
	remaining int
	read      bool
}

func (b *unreadBody) Read(p []byte) (int, error) {
	b.read = true
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.remaining)
	for index := range n {
		p[index] = 'x'
	}
	b.remaining -= n
	return n, nil
}

// viewerOr returns the token of role.
func viewerOr(h *forumHarness, role core.WorkspaceRole) string { return h.tokens[role] }

func repoLinks(count int) []map[string]string {
	out := make([]map[string]string, 0, count)
	for index := range count {
		out = append(out, map[string]string{"target_kind": "repo_path", "target_ref": fmt.Sprintf("app:file-%d", index)})
	}
	return out
}

// TestForumAttributionClaimsAndPacing proves verified handle attribution,
// the live-claim binding and the bound of three claim-originated posts,
// agent pacing, and the refusal order between them (req-forum AC-3.1,
// AC-3.3, AC-3.4; component-forum invariants 4, 5, and 11; DEC-170(3) to
// (5)).
func TestForumAttributionClaimsAndPacing(t *testing.T) {
	h := newForumHarness(t)
	executor := h.tokens[core.WorkspaceRoleExecutor]
	thread := h.thread(executor, "Pacing", "Body")
	threadID := thread["id"].(string)

	// Handles: only the registering connection may name one; a person, a
	// malformed handle, another connection's handle, and a handle the roster
	// no longer holds are 403; a non-string is 422.
	_, other := h.createCompanion(h.operator(), "alpha", `{"name":"Other","capabilities":["forum_participate"]}`)
	h.want(http.StatusOK, other, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"other-agent","display_name":"Other","role_summary":"","is_admin":false}]}`)
	posted := h.comment(h.companion, threadID, map[string]any{"body": "From scout", "agent_handle": "scout"})
	author := posted["author"].(map[string]any)
	requireKeys(t, "Companion author", author, "actor_type", "companion_id", "companion_name", "agent_handle")
	if author["actor_type"] != "companion" || author["companion_id"] != h.companionID || author["companion_name"] != "Scout" || author["agent_handle"] != "scout" {
		t.Fatalf("Companion author = %v", author)
	}
	plain := h.comment(h.companion, threadID, map[string]any{"body": "From the connection"})
	if _, ok := plain["author"].(map[string]any)["agent_handle"]; ok {
		t.Fatalf("a post without a handle = %v", plain)
	}
	for name, c := range map[string]struct {
		token, body string
		status      int
		code        string
	}{
		"person naming a handle":       {executor, `{"body":"x","agent_handle":"scout"}`, http.StatusForbidden, "forbidden"},
		"operator naming a handle":     {h.operator(), `{"body":"x","agent_handle":"scout"}`, http.StatusForbidden, "forbidden"},
		"another connection's handle":  {other, `{"body":"x","agent_handle":"scout"}`, http.StatusForbidden, "forbidden"},
		"malformed handle":             {h.companion, `{"body":"x","agent_handle":"Not A Handle"}`, http.StatusForbidden, "forbidden"},
		"unregistered handle":          {h.companion, `{"body":"x","agent_handle":"ghost"}`, http.StatusForbidden, "forbidden"},
		"non-string handle":            {h.companion, `{"body":"x","agent_handle":7}`, http.StatusUnprocessableEntity, "validation_failed"},
		"agent humans_only on comment": {h.companion, `{"body":"x","humans_only":false}`, http.StatusUnprocessableEntity, "validation_failed"},
	} {
		got := h.do(c.token, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", c.body)
		var body map[string]any
		_ = json.Unmarshal(got.Body.Bytes(), &body)
		if got.Code != c.status || body["error"] != c.code {
			t.Fatalf("%s = %d %s", name, got.Code, got.Body)
		}
	}
	h.wantError(http.StatusForbidden, "forbidden", executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"t","body":"b","agent_handle":"scout"}`)
	// A roster replacement drops the handle at once.
	h.want(http.StatusOK, h.companion, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"scout-two","display_name":"Scout","role_summary":"","is_admin":false}]}`)
	h.wantError(http.StatusForbidden, "forbidden", h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"stale","agent_handle":"scout"}`)
	h.comment(h.companion, threadID, map[string]any{"body": "fresh", "agent_handle": "scout-two"})

	// Agent pacing: an agent request may not set humans_only and may not post
	// into a humans_only sub-forum or onto a humans_only thread.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.companion, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"t","body":"b","humans_only":false}`)
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/subforums/default-product", `{"humans_only":true}`)
	h.wantError(http.StatusConflict, "thread_humans_only", h.companion, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-product","title":"t","body":"b"}`)
	inherited := h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-product","title":"People","body":"b"}`)
	overridden := h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-product","title":"Agents welcome","body":"b","humans_only":false}`)
	if inherited["humans_only"] != true || overridden["humans_only"] != false {
		t.Fatalf("inherited=%v overridden=%v", inherited["humans_only"], overridden["humans_only"])
	}
	h.wantError(http.StatusConflict, "thread_humans_only", h.companion, http.MethodPost, forumBase+"/threads/"+inherited["id"].(string)+"/comments", `{"body":"x"}`)
	h.comment(h.companion, overridden["id"].(string), map[string]any{"body": "allowed"})
	// A later sub-forum change does not reach an existing thread.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/subforums/default-product", `{"humans_only":false}`)
	h.wantError(http.StatusConflict, "thread_humans_only", h.companion, http.MethodPost, forumBase+"/threads/"+inherited["id"].(string)+"/comments", `{"body":"x"}`)

	// Claims: a person's own live claim attaches an origin task link, the
	// pair comes together, and a fourth post under one order is 429 across
	// threads and comments.
	order := h.claim(h.users[core.WorkspaceRoleExecutor], "", "exec-session")
	claimBody := func(extra string) string {
		return `{"body":"claimed` + extra + `","work_order_id":"` + order.ID + `","session_id":"exec-session"}`
	}
	first := h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"Claimed","body":"b","work_order_id":"`+order.ID+`","session_id":"exec-session"}`)
	if first["origin_work_order_id"] != order.ID {
		t.Fatalf("claimed thread = %v", first)
	}
	detail := h.want(http.StatusOK, executor, http.MethodGet, forumBase+"/threads/"+first["id"].(string), "")
	links := detail["links"].([]any)
	if len(links) != 1 || links[0].(map[string]any)["relation"] != "origin" || links[0].(map[string]any)["target_ref"] != order.TaskID {
		t.Fatalf("origin link = %v", links)
	}
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","work_order_id":"`+order.ID+`"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","session_id":"exec-session"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"t","body":"b","humans_only":true,"work_order_id":"`+order.ID+`","session_id":"exec-session"}`)
	for name, body := range map[string]string{
		"wrong session":         `{"body":"x","work_order_id":"` + order.ID + `","session_id":"other"}`,
		"missing order":         `{"body":"x","work_order_id":"missing","session_id":"exec-session"}`,
		"another person's pair": `{"body":"x","work_order_id":"` + order.ID + `","session_id":"exec-session"}`,
	} {
		token := executor
		if name == "another person's pair" {
			token = h.tokens[core.WorkspaceRoleContributor]
		}
		h.wantError(http.StatusForbidden, "forbidden", token, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", body)
	}
	h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", claimBody("2"))
	h.want(http.StatusCreated, executor, http.MethodPost, forumBase+"/threads/"+first["id"].(string)+"/comments", claimBody("3"))
	h.wantError(http.StatusTooManyRequests, "claim_post_limit_reached", executor, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", claimBody("4"))
	h.wantError(http.StatusTooManyRequests, "claim_post_limit_reached", executor, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-general","title":"Fourth","body":"b","work_order_id":"`+order.ID+`","session_id":"exec-session"}`)
	// The thread state check precedes the bound: an archived thread is 409.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/threads/"+first["id"].(string), `{"state":"archived"}`)
	h.wantError(http.StatusConflict, "thread_archived", executor, http.MethodPost, forumBase+"/threads/"+first["id"].(string)+"/comments", claimBody("5"))
	// A request that names a claim is an agent request even from a person.
	paced := h.claim(h.users[core.WorkspaceRoleExecutor], "", "paced-session")
	h.wantError(http.StatusConflict, "thread_humans_only", executor, http.MethodPost, forumBase+"/threads/"+inherited["id"].(string)+"/comments", `{"body":"x","work_order_id":"`+paced.ID+`","session_id":"paced-session"}`)

	// A Companion's claim binds the connection: its own claim works, and a
	// person cannot use it.
	companionOrder := h.claim(h.users[core.WorkspaceRoleOperator], h.companionID, "cmp-session")
	h.want(http.StatusCreated, h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"cmp claim","work_order_id":"`+companionOrder.ID+`","session_id":"cmp-session"}`)
	h.wantError(http.StatusForbidden, "forbidden", h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","work_order_id":"`+companionOrder.ID+`","session_id":"cmp-session"}`)
	h.wantError(http.StatusForbidden, "forbidden", other, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","work_order_id":"`+companionOrder.ID+`","session_id":"cmp-session"}`)

	// Refusal order: the handle check (403) precedes a missing sub-forum
	// (422) and the archived state (409).
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/subforums/default-architecture/archive", "")
	h.wantError(http.StatusForbidden, "forbidden", h.companion, http.MethodPost, forumBase+"/threads", `{"subforum_id":"nowhere","title":"t","body":"b","agent_handle":"ghost"}`)
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.companion, http.MethodPost, forumBase+"/threads", `{"subforum_id":"nowhere","title":"t","body":"b"}`)
	h.wantError(http.StatusConflict, "subforum_archived", h.companion, http.MethodPost, forumBase+"/threads", `{"subforum_id":"default-architecture","title":"t","body":"b"}`)
	// The path row precedes the handle on a comment.
	h.wantError(http.StatusNotFound, "not_found", h.companion, http.MethodPost, forumBase+"/threads/missing/comments", `{"body":"x","agent_handle":"ghost"}`)
	// The closed schema precedes the path row.
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.companion, http.MethodPost, forumBase+"/threads/missing/comments", `{"body":"x","author":"me"}`)
}

// TestForumMentionsAndRedaction proves mention resolution on the redacted
// body against active member user IDs first and active registered handles
// second, exactly and case-sensitively, the bound of 50, and that a secret
// never reaches storage, a response, an audit, or a wakeup (req-forum
// AC-3.2, AC-3.5; component-forum invariants 6 and 10;
// req-security-boundaries REQ-3).
func TestForumMentionsAndRedaction(t *testing.T) {
	h := newForumHarness(t)
	viewer := h.users[core.WorkspaceRoleViewer]
	operator := h.users[core.WorkspaceRoleOperator]
	body := fmt.Sprintf("Hi @%s and (@scout), not @%s or @Scout or a@scout, and @%s again, plus @%s and @nobody.", viewer, strings.ToUpper(viewer), viewer, h.betaUser)
	thread := h.want(http.StatusCreated, h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads", forumJSON(t, map[string]any{"subforum_id": "default-general", "title": "Mentions", "body": body}))
	users := thread["mentioned_users"].([]any)
	handles := thread["mentioned_handles"].([]any)
	if len(users) != 1 || users[0].(map[string]any)["user_id"] != viewer || users[0].(map[string]any)["display_name"] != "Name viewer" || len(handles) != 1 || handles[0] != "scout" {
		t.Fatalf("mentions users=%v handles=%v", users, handles)
	}
	posts := h.committedPosts()
	if len(posts) != 1 || !slices.Equal(posts[0].MentionedUserIDs, []string{viewer}) || posts[0].ThreadTitle != "Mentions" {
		t.Fatalf("after-post = %+v", posts)
	}
	// 50 distinct resolved mentions pass; the 51st is 422.
	var many []string
	for index := range 50 {
		handle := fmt.Sprintf("agent-%02d", index)
		many = append(many, handle)
	}
	roster := []map[string]any{}
	for _, handle := range append(slices.Clone(many), "agent-50") {
		roster = append(roster, map[string]any{"handle": handle, "display_name": handle, "role_summary": "", "is_admin": false})
	}
	h.want(http.StatusOK, h.companion, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", forumJSON(t, map[string]any{"agents": roster}))
	fifty := "@" + strings.Join(many, " @")
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+thread["id"].(string)+"/comments", forumJSON(t, map[string]any{"body": fifty}))
	h.wantError(http.StatusUnprocessableEntity, "validation_failed", h.operator(), http.MethodPost, forumBase+"/threads/"+thread["id"].(string)+"/comments", forumJSON(t, map[string]any{"body": fifty + " @agent-50"}))
	// A user mention resolves against the active member's ID.
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+thread["id"].(string)+"/comments", forumJSON(t, map[string]any{"body": "cc @" + operator}))

	// Redaction: a credential-shaped value in the title or body never comes
	// back and is not stored.
	secret := "ghp_" + strings.Repeat("A1b2C3d4E5", 4)
	redacted := h.want(http.StatusCreated, h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads", forumJSON(t, map[string]any{"subforum_id": "default-general", "title": "Token " + secret, "body": "Body " + secret + " @" + viewer}))
	reply := h.want(http.StatusCreated, h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads/"+redacted["id"].(string)+"/comments", forumJSON(t, map[string]any{"body": "Reply " + secret}))
	for _, text := range []string{forumJSON(t, redacted), forumJSON(t, reply), h.do(h.operator(), http.MethodGet, forumBase+"/threads/"+redacted["id"].(string), "").Body.String(),
		h.do(h.operator(), http.MethodGet, forumBase+"/threads?q=Token", "").Body.String(), h.do(h.operator(), http.MethodPost, forumBase+"/threads/"+redacted["id"].(string)+"/export-planning", "").Body.String()} {
		if strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED") {
			t.Fatalf("a secret or no placeholder in %s", text)
		}
	}
	for _, event := range h.forumEvents("alpha") {
		if strings.Contains(string(event.Payload), secret) || strings.Contains(string(event.Payload), "Body") {
			t.Fatalf("audit holds text: %s", event.Payload)
		}
	}
	if users := redacted["mentioned_users"].([]any); len(users) != 1 {
		t.Fatalf("mentions after redaction = %v", users)
	}
	// A body that redaction grows past its cap is still stored: the cap is
	// judged on the submitted text.
	near := strings.Repeat("x", 16*1024-len(secret)-1) + " " + secret
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+redacted["id"].(string)+"/comments", forumJSON(t, map[string]any{"body": near}))
}

func forumJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// failingForumSecrets is a stored-secret source whose read fails.
type failingForumSecrets struct{ calls atomic.Int32 }

func (s *failingForumSecrets) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	s.calls.Add(1)
	return nil, errors.New("key table unavailable: secret-host:5432")
}

// TestForumRedactionFailureWritesNothing proves done criterion 1's
// redaction failure: when the stored-secret source cannot be read, a thread
// or comment answers the generic 500 with no store text, and no post, audit,
// notice, wakeup, or after-post call exists (component-forum invariant 6;
// req-security-boundaries REQ-3; DEC-105(1)).
func TestForumRedactionFailureWritesNothing(t *testing.T) {
	h := newForumHarness(t)
	thread := h.thread(h.operator(), "Before", "Body")
	threadID := thread["id"].(string)
	eventsBefore, wakeupsBefore, postsBefore := len(h.forumEvents("alpha")), len(h.wakeups()), len(h.committedPosts())
	secrets := &failingForumSecrets{}
	h.server.Forum.Secrets = secrets
	notices := h.server.Changes.Subscribe("alpha", changes.Workspace)
	defer notices.Close()
	for _, request := range []struct{ path, body string }{
		{forumBase + "/threads", `{"subforum_id":"default-general","title":"Never stored","body":"Never stored body"}`},
		{forumBase + "/threads/" + threadID + "/comments", `{"body":"Never stored reply"}`},
	} {
		got := h.wantError(http.StatusInternalServerError, "internal_error", h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, request.path, request.body)
		if strings.Contains(fmt.Sprint(got), "secret-host") || strings.Contains(fmt.Sprint(got), "key table") {
			t.Fatalf("the refusal carries store text: %v", got)
		}
	}
	if secrets.calls.Load() < 2 {
		t.Fatalf("the secret source was read %d times", secrets.calls.Load())
	}
	select {
	case notice := <-notices.C():
		t.Fatalf("a failed post raised a notice: %+v", notice)
	case <-time.After(100 * time.Millisecond):
	}
	h.server.Forum.Secrets = nil
	list := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/threads?q=Never", "")
	detail := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/threads/"+threadID, "")
	if len(list["threads"].([]any)) != 0 || len(detail["comments"].([]any)) != 0 || len(h.forumEvents("alpha")) != eventsBefore ||
		len(h.wakeups()) != wakeupsBefore || len(h.committedPosts()) != postsBefore {
		t.Fatalf("a failed post left a write: threads=%v comments=%v", list, detail["comments"])
	}
}

// TestForumRosterRaceReclaimAndNotices proves the rest of done criterion 3
// at the REST boundary: posts that race a roster replacement are each
// attributed to a handle the connection held when the post committed or are
// refused with 403; the bound of three posts survives a release and reclaim
// of the same order under a new session; and each committed Forum write
// raises one notice for its own workspace only after its commit, while a
// refused write raises none (component-forum invariants 4, 5, and 15;
// req-forum AC-3.3, AC-3.4).
func TestForumRosterRaceReclaimAndNotices(t *testing.T) {
	h := newForumHarness(t)
	thread := h.thread(h.operator(), "Race", "Body")
	threadID := thread["id"].(string)

	// Roster race: replacements flip between holding scout and not.
	var wg sync.WaitGroup
	results := make(chan *forumResponse, 40)
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for index := 0; ; index++ {
			select {
			case <-stop:
				return
			default:
			}
			handle := "scout"
			if index%2 == 1 {
				handle = "scout-off"
			}
			if got := h.call(h.companion, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"`+handle+`","display_name":"Scout","role_summary":"","is_admin":false}]}`); got.code != http.StatusOK {
				t.Errorf("roster replacement = %d %s", got.code, got.raw)
				return
			}
		}
	}()
	var posters sync.WaitGroup
	for range 40 {
		posters.Add(1)
		go func() {
			defer posters.Done()
			results <- h.call(h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"raced","agent_handle":"scout"}`)
		}()
	}
	posters.Wait()
	close(stop)
	wg.Wait()
	close(results)
	stored := 0
	for got := range results {
		switch got.code {
		case http.StatusCreated:
			stored++
			if author := got.body["author"].(map[string]any); author["agent_handle"] != "scout" || author["companion_id"] != h.companionID {
				t.Fatalf("a raced post = %v", got.body)
			}
		case http.StatusForbidden:
			if got.body["error"] != "forbidden" {
				t.Fatalf("a raced refusal = %s", got.raw)
			}
		default:
			t.Fatalf("a raced post = %d %s", got.code, got.raw)
		}
	}
	detail := h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/threads/"+threadID+"?limit=200", "")
	if len(detail["comments"].([]any)) != stored {
		t.Fatalf("stored %d comments, %d answered 201", len(detail["comments"].([]any)), stored)
	}
	h.want(http.StatusOK, h.companion, http.MethodPut, "/v1/workspaces/alpha/companions/self/roster", `{"agents":[{"handle":"scout-off","display_name":"Scout","role_summary":"","is_admin":false}]}`)
	h.wantError(http.StatusForbidden, "forbidden", h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"stale","agent_handle":"scout"}`)

	// The bound survives a release and a reclaim under a new session.
	executor := h.users[core.WorkspaceRoleExecutor]
	order := h.claim(executor, "", "first-session")
	post := func(session string) *forumResponse {
		return h.call(h.tokens[core.WorkspaceRoleExecutor], http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"claimed","work_order_id":"`+order.ID+`","session_id":"`+session+`"}`)
	}
	for range 2 {
		if got := post("first-session"); got.code != http.StatusCreated {
			t.Fatalf("claimed post = %d %s", got.code, got.raw)
		}
	}
	ctx := store.WithWorkspace(h.system, "alpha")
	if _, err := storetest.ReleaseWorkerClaim(ctx, h.st, order.ID, "worker", core.WorkOrderRelease{SessionID: "first-session", Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
		t.Fatal(err)
	}
	if got := post("first-session"); got.code != http.StatusForbidden {
		t.Fatalf("a released claim = %d %s", got.code, got.raw)
	}
	adapter := storetest.For(h.st)
	if _, err := adapter.RecoverWorkOrder(ctx, order.ID, "forum-reclaim", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(executor), OwnerUserID: executor, SessionID: "second-session", ClientToken: "second-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if got := post("second-session"); got.code != http.StatusCreated {
		t.Fatalf("the third post after reclaim = %d %s", got.code, got.raw)
	}
	if got := post("second-session"); got.code != http.StatusTooManyRequests || got.body["error"] != "claim_post_limit_reached" {
		t.Fatalf("the fourth post after reclaim = %d %s", got.code, got.raw)
	}

	// Notices: one per committed write, for its own workspace, after commit.
	alpha := h.server.Changes.Subscribe("alpha", changes.Workspace)
	defer alpha.Close()
	beta := h.server.Changes.Subscribe("beta", changes.Workspace)
	defer beta.Close()
	drain := func(sub *changes.Subscription) bool {
		select {
		case <-sub.C():
			return true
		case <-time.After(100 * time.Millisecond):
			return false
		}
	}
	drain(alpha)
	for _, write := range []struct {
		method, path, body string
		check              func()
	}{
		{http.MethodPost, forumBase + "/threads", `{"subforum_id":"default-general","title":"Noticed","body":"Body"}`, func() {
			if len(h.want(http.StatusOK, h.operator(), http.MethodGet, forumBase+"/threads?q=Noticed", "")["threads"].([]any)) != 1 {
				t.Fatal("the notice came before the thread was readable")
			}
		}},
		{http.MethodPost, forumBase + "/threads/" + threadID + "/comments", `{"body":"Noticed reply"}`, nil},
		{http.MethodPatch, forumBase + "/threads/" + threadID, `{"state":"resolved"}`, nil},
		{http.MethodPost, forumBase + "/threads/" + threadID + "/links", `{"target_kind":"repo_path","target_ref":"app:noticed"}`, nil},
		{http.MethodPatch, forumBase + "/subforums/default-general", `{"description":"noticed"}`, nil},
	} {
		h.do(h.operator(), write.method, write.path, write.body)
		if !drain(alpha) {
			t.Fatalf("%s %s raised no alpha notice", write.method, write.path)
		}
		if write.check != nil {
			write.check()
		}
		if drain(beta) {
			t.Fatalf("%s %s raised a beta notice", write.method, write.path)
		}
	}
	// Refused writes and read marks raise none.
	h.wantError(http.StatusForbidden, "forbidden", h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"x","agent_handle":"ghost"}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/read", "")
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/subforums/default-general", `{"description":"noticed"}`)
	if drain(alpha) {
		t.Fatal("a refused write, a read mark, or an unchanged PATCH raised a notice")
	}
}
