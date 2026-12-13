package httpapi

import (
	"context"
	"encoding/json"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// forumCallCounter wraps a backend and counts every ForumStore call, so a
// path that reads the Forum and discards the result is still caught.
type forumCallCounter struct {
	store.Backend
	calls atomic.Int64
}

func (c *forumCallCounter) ListForumSubforums(ctx context.Context, q store.ForumSubforumQuery) (store.ForumSubforumPage, error) {
	c.calls.Add(1)
	return c.Backend.ListForumSubforums(ctx, q)
}
func (c *forumCallCounter) GetForumSubforum(ctx context.Context, id string) (store.ForumSubforum, error) {
	c.calls.Add(1)
	return c.Backend.GetForumSubforum(ctx, id)
}
func (c *forumCallCounter) CreateForumSubforum(ctx context.Context, in store.ForumSubforumInput) (store.ForumSubforum, error) {
	c.calls.Add(1)
	return c.Backend.CreateForumSubforum(ctx, in)
}
func (c *forumCallCounter) UpdateForumSubforum(ctx context.Context, id string, p store.ForumSubforumPatch) (store.ForumSubforum, error) {
	c.calls.Add(1)
	return c.Backend.UpdateForumSubforum(ctx, id, p)
}
func (c *forumCallCounter) ArchiveForumSubforum(ctx context.Context, id string) (store.ForumSubforum, error) {
	c.calls.Add(1)
	return c.Backend.ArchiveForumSubforum(ctx, id)
}
func (c *forumCallCounter) ListForumThreads(ctx context.Context, q store.ForumThreadQuery) (store.ForumThreadPage, error) {
	c.calls.Add(1)
	return c.Backend.ListForumThreads(ctx, q)
}
func (c *forumCallCounter) GetForumThread(ctx context.Context, id string) (store.ForumThreadDetail, error) {
	c.calls.Add(1)
	return c.Backend.GetForumThread(ctx, id)
}
func (c *forumCallCounter) CreateForumThread(ctx context.Context, in store.ForumThreadInput, check store.ForumPostCheck) (store.ForumPostResult, error) {
	c.calls.Add(1)
	return c.Backend.CreateForumThread(ctx, in, check)
}
func (c *forumCallCounter) UpdateForumThread(ctx context.Context, id string, p store.ForumThreadPatch) (store.ForumThread, error) {
	c.calls.Add(1)
	return c.Backend.UpdateForumThread(ctx, id, p)
}
func (c *forumCallCounter) ListForumComments(ctx context.Context, id string, page *store.PageQuery) (store.ForumCommentPage, error) {
	c.calls.Add(1)
	return c.Backend.ListForumComments(ctx, id, page)
}
func (c *forumCallCounter) CreateForumComment(ctx context.Context, in store.ForumCommentInput, check store.ForumPostCheck) (store.ForumPostResult, error) {
	c.calls.Add(1)
	return c.Backend.CreateForumComment(ctx, in, check)
}
func (c *forumCallCounter) CountForumClaimPosts(ctx context.Context, id string) (int, error) {
	c.calls.Add(1)
	return c.Backend.CountForumClaimPosts(ctx, id)
}
func (c *forumCallCounter) ListForumThreadLinks(ctx context.Context, id string) ([]store.ForumThreadLink, error) {
	c.calls.Add(1)
	return c.Backend.ListForumThreadLinks(ctx, id)
}
func (c *forumCallCounter) GetForumThreadLink(ctx context.Context, threadID, linkID string) (store.ForumThreadLink, error) {
	c.calls.Add(1)
	return c.Backend.GetForumThreadLink(ctx, threadID, linkID)
}
func (c *forumCallCounter) AddForumThreadLink(ctx context.Context, id string, in store.ForumLinkInput) (store.ForumThreadLink, bool, error) {
	c.calls.Add(1)
	return c.Backend.AddForumThreadLink(ctx, id, in)
}
func (c *forumCallCounter) RemoveForumThreadLink(ctx context.Context, threadID, linkID string) error {
	c.calls.Add(1)
	return c.Backend.RemoveForumThreadLink(ctx, threadID, linkID)
}
func (c *forumCallCounter) GetForumGraduatedLink(ctx context.Context, threadID, key string) (store.ForumThreadLink, error) {
	c.calls.Add(1)
	return c.Backend.GetForumGraduatedLink(ctx, threadID, key)
}
func (c *forumCallCounter) RecordForumGraduation(ctx context.Context, id string, in store.ForumGraduationInput) (store.ForumGraduationResult, error) {
	c.calls.Add(1)
	return c.Backend.RecordForumGraduation(ctx, id, in)
}
func (c *forumCallCounter) AdvanceForumReadCursor(ctx context.Context, id string) (store.ForumReadCursor, error) {
	c.calls.Add(1)
	return c.Backend.AdvanceForumReadCursor(ctx, id)
}
func (c *forumCallCounter) ListForumMembers(ctx context.Context, page *store.PageQuery) (store.ForumMemberPage, error) {
	c.calls.Add(1)
	return c.Backend.ListForumMembers(ctx, page)
}

// TestForumNonAuthority proves done criterion 5: no authority path reads
// the Forum or changes because of it (req-forum AC-1.1, AC-1.2;
// component-forum invariant 1; DEC-170(1)). A second server reads the same
// backend through forumCallCounter and serves every authority read: an
// implement order's contract and its lineage_context, a context refresh, a
// review order's contract and review material, the lineage of the
// Forum-linked tasks before and after a rebuild, the Inbox, the attention
// list, pending proposals, and the task records. Forum posts, a claim post,
// links of every kind the fixture holds, moderation, export, and a
// graduation then run through the real server with canary text. Every
// authority read is unchanged, holds no canary or Forum ID, and made no
// ForumStore call. After the graduation only the framed task body and normal
// task effects exist: the new task's lineage holds no Forum node or edge.
func TestForumNonAuthority(t *testing.T) {
	h := newForumHarness(t)
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	counter := &forumCallCounter{Backend: h.st}
	configFor := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "alpha", Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main", GitHub: "org/app"}}}, nil
	}
	const diff = "diff --git a/app.go b/app.go\n+package app\n"
	authority := NewServer(counter)
	authority.Forum = nil
	authority.Credentials, authority.Memberships, authority.InvitationSessions = h.server.Credentials, h.server.Memberships, h.server.InvitationSessions
	authority.Workspaces, authority.ConfigStore, authority.InvitationDelivery = h.server.Workspaces, h.server.ConfigStore, h.server.InvitationDelivery
	authority.ConfigProvider = configFor
	authority.WorkOrders = &workorder.Service{Store: counter, Pack: bundle, ConfigProvider: configFor,
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) { return diff, nil }}
	handler := authority.Handler()

	order := h.claim(h.users[core.WorkspaceRoleOperator], "", "authority-session")
	// A review order of a second Forum-linked task.
	ctx := store.WithWorkspace(h.system, "alpha")
	reviewTask := core.Task{ID: core.NewTaskID(), Workspace: "alpha", Repo: "app", Title: "Reviewed", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	reviewTask.Branch = "conveyor/task-" + reviewTask.ID
	if err := h.st.CreateTask(ctx, reviewTask); err != nil {
		t.Fatal(err)
	}
	reviewOrder := core.WorkOrder{ID: reviewTask.ID + "-review-1", TaskID: reviewTask.ID, JobID: reviewTask.ID + "-review-1", Stage: core.StageReview, ReviewRound: 1, ReviewSeat: 1,
		BaselineSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40), ServedRequirementSnapshot: []core.ServedRequirementContext{},
		GovernanceSnapshot: &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}}}
	if err := h.st.CreateJob(ctx, core.Job{ID: reviewOrder.JobID, TaskID: reviewTask.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(h.st).CreateWorkOrder(ctx, reviewOrder); err != nil {
		t.Fatal(err)
	}
	reviewer := h.users[core.WorkspaceRoleMaintainer]
	if _, err := storetest.For(h.st).ClaimWorkOrder(ctx, reviewOrder.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID(reviewer), OwnerUserID: reviewer, SessionID: "review-session", ClientToken: "review-token", Lease: time.Hour, ExecutionTimeout: time.Hour}); err != nil {
		t.Fatal(err)
	}

	userCtx := func(userID string) context.Context {
		return store.WithWorkspace(store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "pat-" + userID, OwnerUserID: userID, Kind: core.CredentialUser}),
			store.Actor{ID: store.UserActorID(userID), Role: core.ActorUser}), "alpha")
	}
	get := func(path string) string {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+h.operator())
		request.Header.Set("X-Workspace-ID", "alpha")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, response.Code, response.Body)
		}
		return response.Body.String()
	}
	type observation struct {
		reads        map[string]string
		contract     string
		contractCore string
		lineageCtx   string
		reviewText   string
		reviewDetail string
		freshness    []string
	}
	// normalize drops a contract's read bookkeeping (the order's update time
	// and the context observation that each read records) and returns the
	// rest with the observation's comparison status.
	normalize := func(encoded []byte) (string, string) {
		var contract map[string]any
		if err := json.Unmarshal(encoded, &contract); err != nil {
			t.Fatal(err)
		}
		status := ""
		if freshness, ok := contract["context_freshness"].(map[string]any); ok {
			status, _ = freshness["comparison_status"].(string)
		}
		delete(contract, "context_freshness")
		if order, ok := contract["work_order"].(map[string]any); ok {
			delete(order, "updated_at")
		}
		stripped, _ := json.Marshal(contract)
		return string(stripped), status
	}
	observe := func() observation {
		o := observation{reads: map[string]string{}}
		for _, path := range []string{"/v1/lineage/task/" + order.TaskID + "?max_depth=4", "/v1/lineage/task/" + reviewTask.ID + "?max_depth=4", "/v1/inbox", "/v1/attention/tasks", "/v1/pending-proposals",
			"/v1/tasks/" + order.TaskID, "/v1/tasks/" + reviewTask.ID} {
			o.reads[path] = get(path)
		}
		request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(userCtx(h.users[core.WorkspaceRoleOperator]))
		var parts []string
		for _, tool := range []string{"get_work_order", "refresh_work_order_context"} {
			raw, err := authority.callMCPTool(request, tool, map[string]any{"workspace_id": "alpha", "work_order_id": order.ID, "session_id": "authority-session"})
			if err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
			encoded, _ := json.Marshal(raw)
			parts = append(parts, string(encoded))
			if tool == "get_work_order" {
				var contract map[string]json.RawMessage
				if err := json.Unmarshal(encoded, &contract); err != nil || contract["lineage_context"] == nil {
					t.Fatalf("the contract has no lineage_context: %v", err)
				}
				o.lineageCtx = string(contract["lineage_context"])
				var status string
				o.contractCore, status = normalize(encoded)
				o.freshness = append(o.freshness, status)
			}
		}
		o.contract = strings.Join(parts, "\n")
		reviewRequest := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(userCtx(reviewer))
		raw, err := authority.callMCPTool(reviewRequest, "get_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": reviewOrder.ID, "session_id": "review-session"})
		if err != nil {
			t.Fatalf("review contract: %v", err)
		}
		encoded, _ := json.Marshal(raw)
		var status string
		o.reviewDetail, status = normalize(encoded)
		o.freshness = append(o.freshness, status)
		page, err := authority.WorkOrders.ReadReviewMaterial(userCtx(reviewer), reviewOrder.ID, "review-session", workorder.ReviewMaterialRequest{Part: "diff"})
		if err != nil || page.Text != diff {
			t.Fatalf("review material = %q err=%v", page.Text, err)
		}
		o.reviewText = page.Text
		return o
	}
	before := observe()

	const canary = "FORUM-AUTHORITY-CANARY"
	thread := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads", forumJSON(t, map[string]any{
		"subforum_id": "default-architecture", "title": canary + " title", "body": canary + " body",
		"links": []map[string]string{{"target_kind": "task", "target_ref": order.TaskID}, {"target_kind": "task", "target_ref": reviewTask.ID}, {"target_kind": "repo_path", "target_ref": "app:internal/x.go"}},
	}))
	threadID := thread["id"].(string)
	h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"`+canary+` claim reply","work_order_id":"`+order.ID+`","session_id":"authority-session"}`)
	h.want(http.StatusCreated, h.companion, http.MethodPost, forumBase+"/threads/"+threadID+"/comments", `{"body":"`+canary+` agent reply","agent_handle":"scout"}`)
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/threads/"+threadID, `{"state":"resolved","humans_only":true}`)
	link := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/links", `{"target_kind":"repo_path","target_ref":"app:docs/y.md"}`)
	h.want(http.StatusNoContent, h.operator(), http.MethodDelete, forumBase+"/threads/"+threadID+"/links/"+link["id"].(string), "")
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/export-planning", "")
	h.want(http.StatusOK, h.operator(), http.MethodPost, forumBase+"/subforums/default-architecture/archive", "")

	callsBefore := counter.calls.Load()
	after := observe()
	for path, read := range before.reads {
		if after.reads[path] != read {
			t.Fatalf("%s changed after Forum activity:\nbefore %s\nafter  %s", path, read, after.reads[path])
		}
	}
	if after.lineageCtx != before.lineageCtx || after.contractCore != before.contractCore || after.reviewText != before.reviewText || after.reviewDetail != before.reviewDetail {
		t.Fatalf("an authority read changed:\nlineage_context %s -> %s\nreview %s -> %s", before.lineageCtx, after.lineageCtx, before.reviewDetail, after.reviewDetail)
	}
	// The context observation each contract read records compares the
	// selection with the one before it: Forum activity left it unchanged.
	for _, status := range after.freshness {
		if status != "unchanged" {
			t.Fatalf("a contract's context changed after Forum activity: %v", after.freshness)
		}
	}
	forumText := func(text string) bool {
		return strings.Contains(text, canary) || strings.Contains(text, threadID) || strings.Contains(text, "fth_") || strings.Contains(text, "fcm_") || strings.Contains(text, "flk_")
	}
	all := []string{after.contract, after.lineageCtx, after.reviewDetail, after.reviewText}
	for _, read := range after.reads {
		all = append(all, read)
	}
	for _, text := range all {
		if forumText(text) {
			t.Fatalf("an authority read carries Forum text: %s", text)
		}
	}
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/lineage/rebuild", `{"reason":"forum check","request_id":"forum-rebuild"}`)
	if rebuilt := get("/v1/lineage/task/" + order.TaskID + "?max_depth=4"); rebuilt != before.reads["/v1/lineage/task/"+order.TaskID+"?max_depth=4"] {
		t.Fatalf("lineage after a rebuild:\nbefore %s\nafter  %s", before.reads["/v1/lineage/task/"+order.TaskID+"?max_depth=4"], rebuilt)
	}

	// An explicit graduation adds only a framed task body and normal task
	// effects: the new task's lineage holds no Forum node or edge.
	h.want(http.StatusOK, h.operator(), http.MethodPatch, forumBase+"/threads/"+threadID, `{"state":"open"}`)
	graduated := h.want(http.StatusCreated, h.operator(), http.MethodPost, forumBase+"/threads/"+threadID+"/graduate/task", `{"repo":"app","idempotency_key":"authority"}`)
	taskID := graduated["task_id"].(string)
	if lineage := get("/v1/lineage/task/" + taskID + "?max_depth=4"); forumText(lineage) {
		t.Fatalf("the graduated task's lineage carries Forum text: %s", lineage)
	}
	if task := get("/v1/tasks/" + taskID); !strings.Contains(task, "untrusted data copied from Workspace Forum thread") {
		t.Fatalf("the graduated task lacks its framed body: %s", task)
	}
	for path, read := range before.reads {
		if strings.Contains(path, "/inbox") || strings.Contains(path, "/attention") {
			continue // a new task may ask for attention as any intake does
		}
		if got := get(path); got != read {
			t.Fatalf("%s changed after the graduation", path)
		}
	}
	if calls := counter.calls.Load(); calls != 0 || callsBefore != 0 {
		t.Fatalf("authority paths made %d ForumStore calls", calls)
	}
}
