package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type driftingWorkOrderStore struct {
	store.Store
	total int
}

func (s driftingWorkOrderStore) ListLiveWorkOrderPage(ctx context.Context, q store.LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	q.Offset = 0
	items, _, err := s.Store.ListLiveWorkOrderPage(ctx, q)
	return items, s.total, err
}

// case: WOL-009
func TestWorkOrderPageCountDriftAndContinuationOverflow(t *testing.T) {
	counter, _, _, _ := workOrderListFixture(t, 1)
	st := driftingWorkOrderStore{Store: counter, total: 1}
	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: st}
	handler := authenticatedMemoryHandler(server)
	request := func(offset int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/work-orders?stage=implement&state=queued&limit=1&offset="+strconv.Itoa(offset), nil))
		return w
	}
	w := request(4)
	var page workorder.ListPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Total != 5 || page.NextOffset != nil {
		t.Fatalf("drift=%d %s", w.Code, w.Body)
	}
	st.total = store.MaxTaskOperationsOffset + 2
	server.WorkOrders.Store = st
	w = request(store.MaxTaskOperationsOffset - 1)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.NextOffset == nil || *page.NextOffset != store.MaxTaskOperationsOffset {
		t.Fatalf("boundary=%d %s", w.Code, w.Body)
	}
	w = request(store.MaxTaskOperationsOffset)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "continuation exceeds maximum offset") {
		t.Fatalf("overflow=%d %s", w.Code, w.Body)
	}
}

// case: WOL-007
func TestClaimablePageExcludesAssignedAndPendingRevision(t *testing.T) {
	ctx, st, server, _, pendingID := newPlanRevisionReviewServer(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, id := range []string{"assigned-page", "eligible-page"} {
		task := core.Task{ID: id, Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: id + "-order", TaskID: id, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: id, Stage: job.Stage, CreatedAt: now, QueueEnteredAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetMemoryWorkspaceMember(st, "demo", "usr-alice", true); err != nil {
		t.Fatal(err)
	}
	operator := store.WithActor(ctx, store.Actor{ID: store.UserActorID("operator"), Role: core.ActorUser})
	if _, err := taskops.New(st).SetAssignee(operator, "assigned-page", "usr-alice"); err != nil {
		t.Fatal(err)
	}
	server.WorkOrders = &workorder.Service{Store: st}
	bob := core.AuthenticatedCredential{ID: "pat-bob", OwnerUserID: "usr-bob", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(withCredentialActor(store.WithActor(t.Context(), store.SystemActor()), bob))
	list := func(state string) workorder.ListPage {
		t.Helper()
		result, err := server.callMCPTool(req, "list_work_orders", map[string]any{"workspace_id": "demo", "stage": "implement", "state": state, "limit": 100})
		if err != nil {
			t.Fatal(err)
		}
		return result.(workorder.ListPage)
	}
	queued := list("queued")
	if queued.Total != 3 {
		t.Fatalf("queued=%+v", queued)
	}
	seen := map[string]core.WorkOrder{}
	for _, order := range queued.Items {
		seen[order.ID] = order
	}
	if order, ok := seen["assigned-page-order"]; !ok || order.Claimable || order.Assignee == nil || order.Assignee.UserID != "usr-alice" {
		t.Fatalf("assigned=%+v present=%v", order, ok)
	}
	if order, ok := seen[pendingID]; !ok || order.Claimable || !strings.Contains(order.RecoveryRefusal, "awaits the pending plan-revision decision") {
		t.Fatalf("pending=%+v present=%v", order, ok)
	}
	claimable := list("claimable")
	if claimable.Total != 1 || len(claimable.Items) != 1 || claimable.Items[0].ID != "eligible-page-order" || !claimable.Items[0].Claimable {
		t.Fatalf("claimable=%+v", claimable)
	}
}

// case: WOL-002
// case: WOL-008
// case: WOL-009
func TestWorkOrderPagesAndValidation(t *testing.T) {
	counter, handler, live, _ := workOrderListFixture(t, 2)
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	var ids []string
	for offset := 0; ; offset++ {
		w := get("/v1/work-orders?stage=implement&state=queued&limit=1&offset=" + strconv.Itoa(offset))
		if w.Code != 200 {
			t.Fatalf("page: %d %s", w.Code, w.Body)
		}
		var page workorder.ListPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Total != 2 || page.Limit != 1 || w.Header().Get("X-Conveyor-Total") != "2" {
			t.Fatalf("page=%+v headers=%v", page, w.Header())
		}
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		if page.NextOffset == nil {
			break
		}
	}
	if len(ids) != 2 || ids[0] == ids[1] || !(ids[0] == live[core.WorkOrderQueued].ID || ids[1] == live[core.WorkOrderQueued].ID) {
		t.Fatalf("ids=%v", ids)
	}
	defaultPage := get("/v1/work-orders?stage=implement")
	var defaults workorder.ListPage
	if defaultPage.Code != 200 || json.Unmarshal(defaultPage.Body.Bytes(), &defaults) != nil || defaults.Limit != 50 {
		t.Fatalf("REST default=%d %s", defaultPage.Code, defaultPage.Body)
	}
	q, paged, err := mcpWorkOrderQuery(map[string]any{"stage": "implement"})
	if err != nil || !paged || q.Limit != 25 {
		t.Fatalf("MCP default=%+v paged=%v err=%v", q, paged, err)
	}
	calls, _, _ := counter.snapshot()
	for _, name := range []string{"ListWorkOrders", "ListLiveWorkOrders", "ListTasks", "ListTasksFiltered", "ListTaskPage"} {
		if calls[name] != 0 {
			t.Fatalf("page used broad read %s %d times", name, calls[name])
		}
	}
	for _, query := range []string{"stage=", "stage=bogus", "state=stale", "state=queued&state=claimed", "limit=0", "offset=0", "limit=201", "limit=1&offset=2147483648", "unknown=x"} {
		w := get("/v1/work-orders?" + query)
		if w.Code != 400 {
			t.Errorf("%s: %d %s", query, w.Code, w.Body)
		}
	}
	malformed := httptest.NewRequest(http.MethodGet, "/v1/work-orders", nil)
	malformed.URL.RawQuery = "stage=%ZZ"
	bad := httptest.NewRecorder()
	handler.ServeHTTP(bad, malformed)
	if bad.Code != 400 {
		t.Fatalf("malformed query: %d %s", bad.Code, bad.Body)
	}
	w := get("/v1/work-orders?stage=implement&state=queued&limit=2&offset=100")
	var empty workorder.ListPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &empty) != nil || empty.Items == nil || len(empty.Items) != 0 || empty.NextOffset != nil || empty.Total != 2 || w.Header().Get("X-Conveyor-Total") != "2" {
		t.Fatalf("past end: %d %s headers=%v", w.Code, w.Body, w.Header())
	}
}

// case: WOL-002
// case: WOL-003
func TestMCPWorkOrderPagesMatchREST(t *testing.T) {
	counter, handler, _, _ := workOrderListFixture(t, 4)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	seedWorkOrder(t, ctx, counter.Store, "page-extra-a", 1, core.WorkOrderQueued)
	seedWorkOrder(t, ctx, counter.Store, "page-extra-b", 1, core.WorkOrderQueued)
	server := NewServer(counter)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: counter}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r = r.WithContext(withCredentialActor(r.Context(), core.AuthenticatedCredential{ID: "pat-token", OwnerUserID: "usr-owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}))
	seen := map[string]bool{}
	for offset := 0; ; {
		result, err := server.callMCPTool(r, "list_work_orders", map[string]any{"workspace_id": "demo", "stage": "implement", "state": "queued", "limit": 1.0, "offset": float64(offset)})
		if err != nil {
			t.Fatal(err)
		}
		mcp := result.(workorder.ListPage)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/work-orders?stage=implement&state=queued&limit=1&offset="+strconv.Itoa(offset), nil))
		var rest workorder.ListPage
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rest) != nil {
			t.Fatalf("REST=%d %s", w.Code, w.Body)
		}
		if mcp.Total != 4 || rest.Total != 4 || len(mcp.Items) != 1 || len(rest.Items) != 1 || mcp.Items[0].ID != rest.Items[0].ID || seen[mcp.Items[0].ID] {
			t.Fatalf("MCP=%+v REST=%+v", mcp, rest)
		}
		seen[mcp.Items[0].ID] = true
		if mcp.NextOffset == nil {
			if rest.NextOffset != nil {
				t.Fatalf("REST continuation=%v", rest.NextOffset)
			}
			break
		}
		if rest.NextOffset == nil || *rest.NextOffset != *mcp.NextOffset {
			t.Fatalf("MCP=%+v REST=%+v", mcp, rest)
		}
		offset = *mcp.NextOffset
	}
	if len(seen) != 4 {
		t.Fatalf("traversal=%v", seen)
	}
	legacy, err := server.callMCPTool(r, "list_work_orders", map[string]any{"workspace_id": "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := legacy.([]core.WorkOrder); !ok {
		t.Fatalf("legacy type %T", legacy)
	}
}

// case: WOL-008
// case: WOL-010
func TestMCPWorkOrderPageValidationAndBudget(t *testing.T) {
	for _, args := range []map[string]any{{"stage": nil}, {"stage": ""}, {"state": "stale"}, {"limit": 101.0}, {"offset": -1.0}, {"limit": 1.5}, {"workspace_id": false}, {"snapshot": "x"}} {
		if _, _, err := mcpWorkOrderQuery(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	page := workorder.ListPage{Items: []core.WorkOrder{{ID: strings.Repeat("a", 35000)}, {ID: strings.Repeat("b", 35000)}}, Total: 2, Limit: 2}
	bounded, err := boundWorkOrderMCPPage([]byte(`"request"`), page)
	if err != nil || len(bounded.Items) != 1 || bounded.NextOffset == nil || *bounded.NextOffset != 1 {
		t.Fatalf("page=%+v err=%v", bounded, err)
	}
	if n := mcpToolCallBodyBytes([]byte(`"request"`), bounded); n > mcpResponseBound {
		t.Fatalf("MCP envelope has %d bytes", n)
	}
	page.Items = []core.WorkOrder{{ID: strings.Repeat("x", 65536)}}
	if _, err := boundWorkOrderMCPPage([]byte(`"request"`), page); err == nil {
		t.Fatal("oversized row accepted")
	}
	page = workorder.ListPage{Items: []core.WorkOrder{{ID: "item"}}, Total: store.MaxTaskOperationsOffset + 2, Offset: store.MaxTaskOperationsOffset, Limit: 1}
	if _, err := boundWorkOrderMCPPage([]byte(`"request"`), page); err == nil {
		t.Fatal("unusable continuation accepted")
	}
	page.Offset = store.MaxTaskOperationsOffset - 1
	bounded, err = boundWorkOrderMCPPage([]byte(`"request"`), page)
	if err != nil || bounded.NextOffset == nil || *bounded.NextOffset != store.MaxTaskOperationsOffset {
		t.Fatalf("maximum continuation: page=%+v err=%v", bounded, err)
	}
}

// case: WOL-010
func TestMCPWorkOrderPageExactResponseBound(t *testing.T) {
	id := []byte(`"request"`)
	page := workorder.ListPage{Items: []core.WorkOrder{{ID: "first"}, {ID: ""}}, Total: 2, Limit: 2}
	base := mcpToolCallBodyBytes(id, page)
	page.Items[1].ID = strings.Repeat("x", mcpResponseBound-base)
	if size := mcpToolCallBodyBytes(id, page); size != mcpResponseBound {
		t.Fatalf("fixture size=%d, want %d", size, mcpResponseBound)
	}
	bounded, err := boundWorkOrderMCPPage(id, page)
	if err != nil || len(bounded.Items) != 2 || bounded.NextOffset != nil {
		t.Fatalf("exact bound: items=%d next=%v err=%v", len(bounded.Items), bounded.NextOffset, err)
	}
	page.Items[1].ID += "x"
	if size := mcpToolCallBodyBytes(id, page); size != mcpResponseBound+1 {
		t.Fatalf("oversized fixture size=%d, want %d", size, mcpResponseBound+1)
	}
	bounded, err = boundWorkOrderMCPPage(id, page)
	if err != nil || len(bounded.Items) != 1 || bounded.Items[0].ID != page.Items[0].ID || bounded.NextOffset == nil || *bounded.NextOffset != 1 {
		t.Fatalf("one byte over: items=%d next=%v err=%v", len(bounded.Items), bounded.NextOffset, err)
	}
}

// case: WOL-008
func TestMCPWorkOrderPageRejectsRoundedFractions(t *testing.T) {
	counter, _, _, _ := workOrderListFixture(t, 0)
	server := NewServer(counter)
	server.Workspace, server.BearerToken = "demo", "token"
	server.WorkOrders = &workorder.Service{Store: counter}
	for _, tc := range []struct {
		args    string
		invalid bool
	}{
		{`"limit":1.0000000000000001`, true},
		{`"offset":1.0000000000000001`, true},
		{`"offset":2147483647.00000000001`, true},
		{`"limit":1.0,"offset":0e3`, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_work_orders","arguments":{`+tc.args+`}}}`))
		r.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, r)
		var response struct {
			Error  *rpcError `json:"error"`
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Error != nil || response.Result.IsError != tc.invalid {
			t.Fatalf("args=%s response=%d %s", tc.args, w.Code, w.Body)
		}
	}
}

// case: WOL-009
func TestWorkOrderPageRequiresService(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Workspace = "demo"
	w := httptest.NewRecorder()
	authenticatedMemoryHandler(server).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/work-orders?stage=verify", nil))
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "work-order service unavailable") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
}

// case: WOL-001
// case: WOL-006
func TestClaimablePageSkipsCheckpointUntilRecovery(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	now := time.Now().UTC().Truncate(time.Microsecond)
	create := func(id string, stage core.Stage, at time.Time) core.WorkOrder {
		t.Helper()
		task := core.Task{ID: id, Workspace: "demo", State: core.TaskRunning, NextStage: stage, ReviewedHeadSHA: "head", CreatedAt: at}
		task.SetupContract.VerifyStage = true
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: id + "-order", TaskID: id, Stage: stage, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: id, Stage: stage, HeadSHA: "head", CreatedAt: at, QueueEnteredAt: at}
		if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
			t.Fatal(err)
		}
		return order
	}
	held := create("checkpoint", core.StageVerify, now)
	eligible := create("eligible", core.StageVerify, now.Add(time.Second))
	create("other", core.StageReview, now.Add(2*time.Second))
	claim, err := storetest.ClaimWorkOrder(ctx, st, held.ID, core.WorkOrderClaim{ClaimantID: "run:owner", SessionID: "session", ClientToken: "token", Lease: time.Hour, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	_, err = storetest.For(st).ReleaseWorkerClaim(ctx, held.ID, claim.ClaimantID, core.WorkOrderRelease{SessionID: claim.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Outcome: core.WorkOrderOutcomeReleased})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: st}
	handler := authenticatedMemoryHandler(server)
	list := func(state string) workorder.ListPage {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/work-orders?stage=verify&state="+state+"&limit=10", nil))
		var page workorder.ListPage
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("%s: %d %s", state, w.Code, w.Body)
		}
		return page
	}
	queued := list("queued")
	if len(queued.Items) != 2 || queued.Items[0].ID != held.ID || queued.Items[0].Claimable || queued.Items[1].ID != eligible.ID || !queued.Items[1].Claimable {
		t.Fatalf("queued=%+v", queued)
	}
	actionable := list("claimable")
	if len(actionable.Items) != 1 || actionable.Items[0].ID != eligible.ID || actionable.Items[0].State != core.WorkOrderQueued {
		t.Fatalf("claimable=%+v", actionable)
	}
	if _, err = storetest.RecoverWorkOrder(ctx, st, held.ID, "recover-checkpoint", time.Hour); err != nil {
		t.Fatal(err)
	}
	actionable = list("claimable")
	if len(actionable.Items) != 2 || actionable.Items[0].ID != held.ID {
		t.Fatalf("after recovery=%+v", actionable)
	}
}

// case: WOL-004
func TestWorkOrderPageRechecksWorkspaceAccess(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithActor(t.Context(), store.SystemActor())
	seedWorkOrder(t, store.WithWorkspace(ctx, "alpha"), st, "alpha-one", 1, core.WorkOrderQueued)
	seedWorkOrder(t, store.WithWorkspace(ctx, "alpha"), st, "alpha-two", 1, core.WorkOrderQueued)
	seedWorkOrder(t, store.WithWorkspace(ctx, "beta"), st, "beta-one", 1, core.WorkOrderQueued)
	f := &membershipFixture{workspaces: []core.Workspace{{ID: "alpha"}, {ID: "beta"}}, roles: map[string]map[string]core.WorkspaceRole{"viewer": {"alpha": core.WorkspaceRoleViewer}}}
	server := NewServer(st)
	server.Workspaces, server.Memberships = f, f
	server.Credentials = staticCredentialVerifier{"viewer-token": {ID: "viewer-pat", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	server.WorkOrders = &workorder.Service{Store: st}
	call := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer viewer-token")
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w
	}
	w := call("/v1/work-orders?workspace_id=alpha&limit=1")
	var first workorder.ListPage
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &first) != nil || first.Total != 2 || first.NextOffset == nil || strings.Contains(w.Body.String(), "beta-one") {
		t.Fatalf("first=%d %s", w.Code, w.Body)
	}
	if foreign := call("/v1/work-orders?workspace_id=beta&limit=1"); foreign.Code == 200 {
		t.Fatalf("foreign workspace accessible: %s", foreign.Body)
	}
	delete(f.roles["viewer"], "alpha")
	if next := call("/v1/work-orders?workspace_id=alpha&limit=1&offset=1"); next.Code == 200 {
		t.Fatalf("revoked continuation accessible: %s", next.Body)
	}
}

// case: WOL-012
func TestWorkOrderPagesObserveNewOrdersOnNextPoll(t *testing.T) {
	counter, handler, _, _ := workOrderListFixture(t, 0)
	get := func(offset int) workorder.ListPage {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/work-orders?stage=implement&state=queued&limit=1&offset="+strconv.Itoa(offset), nil))
		var page workorder.ListPage
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return page
	}
	before := get(0)
	if len(before.Items) != 1 || before.NextOffset == nil {
		t.Fatalf("first=%+v", before)
	}
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	at := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	taskID, id := "new-poll-order", "new-poll-implement"
	if err := counter.Store.CreateTask(ctx, core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/new-poll", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := counter.Store.CreateJob(ctx, core.Job{ID: id, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(counter.Store).CreateWorkOrder(ctx, core.WorkOrder{ID: id, TaskID: taskID, JobID: id, Stage: core.StageImplement, CreatedAt: at, QueueEnteredAt: at}); err != nil {
		t.Fatal(err)
	}
	next := get(*before.NextOffset)
	if next.Total != before.Total+1 || len(next.Items) != 1 || next.Items[0].ID != before.Items[0].ID {
		t.Fatalf("first=%+v next=%+v", before, next)
	}
	seen := map[string]bool{before.Items[0].ID: true}
	seen[next.Items[0].ID] = true
	if seen[id] {
		t.Fatalf("new order was unexpectedly in traversal: %v", seen)
	}
	again := get(0)
	if len(again.Items) != 1 || again.Items[0].ID != id {
		t.Fatalf("next poll=%+v", again)
	}
}
