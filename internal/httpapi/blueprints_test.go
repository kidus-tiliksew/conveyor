package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type decompositionFixture struct {
	ID        string   `json:"id"`
	Repo      string   `json:"repo"`
	Summary   string   `json:"summary"`
	DependsOn []string `json:"depends_on"`
}

// materializeBlueprint creates an anchor and fans it out into children through
// the ordinary approval path, so the fixture exercises the same relations the
// projection reads.
func materializeBlueprint(t *testing.T, st store.Store, id string, items []decompositionFixture) core.Task {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	anchor := core.Task{
		ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-" + id, Title: "Ship bounded retries",
		Source: "planning", State: core.TaskAwaiting, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, anchor); err != nil {
		t.Fatal(err)
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: anchor.ID, Content: "# Blueprint\n\nDeliver bounded retries.",
		Decomposition: core.JSONPayload(items),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ApproveSpecVersionAndMaterialize(ctx, anchor.ID, spec.Version); err != nil {
		t.Fatal(err)
	}
	materialized, err := st.GetTask(ctx, anchor.ID)
	if err != nil {
		t.Fatal(err)
	}
	return materialized
}

func childBySub(t *testing.T, anchor core.Task, sub string) core.TaskRelation {
	t.Helper()
	for _, child := range anchor.Children {
		if child.OriginSubID == sub {
			return child
		}
	}
	t.Fatalf("anchor has no child %s: %+v", sub, anchor.Children)
	return core.TaskRelation{}
}

func listBlueprintViews(t *testing.T, handler http.Handler) []blueprintView {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/blueprints?workspace_id=demo", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("blueprints status=%d body=%s", response.Code, response.Body.String())
	}
	var views []blueprintView
	if err := json.Unmarshal(response.Body.Bytes(), &views); err != nil {
		t.Fatal(err)
	}
	return views
}

func listActivityTaskIDs(t *testing.T, handler http.Handler, path string) []string {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
	}
	var items []activityItem
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.Task.ID)
	}
	return ids
}

// AC-1: the board feed and its counts drop blueprint anchors, and the children
// it materialized stay ordinary tasks on it.
func TestActivityFeedExcludesBlueprintAnchorsButKeepsChildren(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	anchor := materializeBlueprint(t, st, "anchor-feed", []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "First"},
		{ID: "SUB-2", Repo: "conveyor", Summary: "Second", DependsOn: []string{"SUB-1"}},
	})
	ordinary := core.Task{
		ID: "ordinary-task", Workspace: "demo", Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-ordinary-task", Title: "Unrelated work",
		State: core.TaskQueued, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, ordinary); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	authenticatedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, authenticatedMemoryRead(server, r))
	})

	feed := listActivityTaskIDs(t, authenticatedHandler, "/v1/activity?workspace_id=demo")
	for _, id := range feed {
		if id == anchor.ID {
			t.Fatalf("board feed still carries the blueprint anchor: %v", feed)
		}
	}
	if len(feed) != 3 {
		t.Fatalf("board feed=%v, want the two children plus the ordinary task", feed)
	}
}

// AC-5: only the ambient board presentation moves — the review inbox
// projection still carries an anchor so its spec-gate card is unchanged.
func TestReviewInboxKeepsBlueprintAnchors(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	anchor := materializeBlueprint(t, st, "anchor-inbox", []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "First"},
	})
	// An anchor awaiting its spec gate has not materialized children yet, so
	// it is not classified as an anchor at all and stays on the board too.
	gated := core.Task{
		ID: "gated-blueprint", Workspace: "demo", Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-gated-blueprint", Title: "Blueprint awaiting approval",
		State: core.TaskAwaiting, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, gated); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	authenticatedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, authenticatedMemoryRead(server, r))
	})

	inbox := listActivityTaskIDs(t, authenticatedHandler, "/v1/reviews?workspace_id=demo")
	found := false
	for _, id := range inbox {
		if id == anchor.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("review inbox dropped the blueprint anchor: %v", inbox)
	}
	board := listActivityTaskIDs(t, authenticatedHandler, "/v1/activity?workspace_id=demo")
	gatedOnBoard := false
	for _, id := range board {
		if id == gated.ID {
			gatedOnBoard = true
		}
	}
	if !gatedOnBoard {
		t.Fatalf("a blueprint awaiting its spec gate left the board: %v", board)
	}
}

// boardPage is one Board activity response's rows and paging headers.
type boardPage struct {
	ids                  []string
	total, limit, offset string
	etag                 string
	code                 int
}

func (f *activityConditionalFixture) boardPage(path, etag string) boardPage {
	f.t.Helper()
	response := f.read(path, etag)
	page := boardPage{
		code: response.Code, etag: response.Header().Get("ETag"),
		total: response.Header().Get("X-Conveyor-Total"), limit: response.Header().Get("X-Conveyor-Limit"),
		offset: response.Header().Get("X-Conveyor-Offset"),
	}
	if response.Code == http.StatusNotModified {
		return page
	}
	if response.Code != http.StatusOK {
		f.t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
	}
	var items []activityItem
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		f.t.Fatal(err)
	}
	for _, item := range items {
		page.ids = append(page.ids, item.Task.ID)
	}
	return page
}

// childTask creates a task naming parent as its blueprint parent, without
// an event, so only the tasks row changes.
func (f *activityConditionalFixture) childTask(id, parent string, created time.Time) {
	f.t.Helper()
	if err := f.base.CreateTask(f.ctx, core.Task{ID: id, Workspace: "demo", Title: "Title " + id, Repo: "conveyor", ParentTaskID: parent, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: created}); err != nil {
		f.t.Fatal(err)
	}
}

// The Board's activity read excludes blueprint anchors before it pages, so
// X-Conveyor-Total and every page count only the rows the Board shows and
// the last page is full or ends the list, while GET /v1/reviews still lists
// the anchors (component-web-task-surfaces invariant 15 and public surfaces;
// req-operator-next-action AC-6.12).
func TestBoardActivityPagesExcludeBlueprintAnchors(t *testing.T) {
	f := newActivityConditionalFixture(t)
	created := func(minutes int) time.Time { return f.now.Add(-time.Duration(minutes) * time.Minute) }
	seed := func(id string, state core.TaskState, minutes int) {
		t.Helper()
		if err := f.base.CreateTask(f.ctx, core.Task{ID: id, Workspace: "demo", Title: "Title " + id, Repo: "conveyor", State: state, NextStage: core.StageImplement, CreatedAt: created(minutes)}); err != nil {
			t.Fatal(err)
		}
	}
	// Anchors at the head, the middle, and the tail of the creation order:
	// paging before dropping them gave short pages and an empty last page.
	seed("anchor-head", core.TaskAwaiting, 10)
	seed("row-1", core.TaskQueued, 20)
	seed("row-2", core.TaskQueued, 30)
	seed("anchor-middle", core.TaskAwaiting, 40)
	seed("row-3", core.TaskQueued, 50)
	seed("anchor-tail", core.TaskAwaiting, 200)
	f.childTask("child-head", "anchor-head", created(60))
	f.childTask("child-middle", "anchor-middle", created(70))
	f.childTask("child-tail", "anchor-tail", created(80))
	shown := []string{"row-1", "row-2", "row-3", "child-head", "child-middle", "child-tail"}
	anchors := []string{"anchor-head", "anchor-middle", "anchor-tail"}

	for _, limit := range []int{1, 2, 4, 6, 100} {
		var ids []string
		for offset := 0; ; offset += limit {
			page := f.boardPage(fmt.Sprintf("/v1/activity?limit=%d&offset=%d", limit, offset), "")
			if page.total != strconv.Itoa(len(shown)) || page.limit != strconv.Itoa(limit) || page.offset != strconv.Itoa(offset) {
				t.Fatalf("limit %d offset %d headers total=%s limit=%s offset=%s, want total %d", limit, offset, page.total, page.limit, page.offset, len(shown))
			}
			if want := min(limit, max(len(shown)-offset, 0)); len(page.ids) != want {
				t.Fatalf("limit %d offset %d holds %v, want %d rows", limit, offset, page.ids, want)
			}
			ids = append(ids, page.ids...)
			if len(page.ids) == 0 {
				break
			}
		}
		if !slices.Equal(ids, shown) {
			t.Fatalf("limit %d pages = %v, want %v", limit, ids, shown)
		}
	}
	reviews := listActivityTaskIDs(t, f.handler, "/v1/reviews")
	for _, anchor := range anchors {
		if !slices.Contains(reviews, anchor) {
			t.Fatalf("GET /v1/reviews dropped blueprint anchor %s: %v", anchor, reviews)
		}
	}
}

// When a listed task gains its first child, the Board's old tag must not
// admit a 304: the anchor rule reads only tasks rows, which the validation
// read signs, so the tag changes although the total does not
// (component-web-task-surfaces invariants 17 and 18).
func TestBoardActivityTagChangesWhenListedTaskGainsFirstChild(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("becomes-anchor", core.TaskQueued)
	other := f.task("stays-listed", core.TaskQueued)
	cold := f.boardPage("/v1/activity", "")
	if cold.code != http.StatusOK || cold.total != "2" || !slices.Contains(cold.ids, "becomes-anchor") || cold.etag == "" {
		t.Fatalf("cold read = %+v", cold)
	}
	if warm := f.boardPage("/v1/activity", cold.etag); warm.code != http.StatusNotModified {
		t.Fatalf("unchanged Board read status=%d, want 304", warm.code)
	}

	// The child is created without an event, so only the tasks rows change.
	f.childTask("first-child", "becomes-anchor", other.CreatedAt.Add(-time.Minute))
	f.counted.reset()
	changed := f.boardPage("/v1/activity", cold.etag)
	if changed.code != http.StatusOK {
		t.Fatalf("the old tag admitted status=%d after a listed task gained its first child", changed.code)
	}
	if changed.total != "2" || !slices.Equal(changed.ids, []string{"stays-listed", "first-child"}) {
		t.Fatalf("after the first child total=%s rows=%v, want 2 rows without the new anchor", changed.total, changed.ids)
	}
	if changed.etag == "" || changed.etag == cold.etag {
		t.Fatalf("tag after the first child = %q, before = %q", changed.etag, cold.etag)
	}
	if again := f.boardPage("/v1/activity", changed.etag); again.code != http.StatusNotModified {
		t.Fatalf("the new tag status=%d, want 304", again.code)
	}
}

// AC-2/AC-3: the projection carries the governing spec, dependency-ordered
// children, an honest merged-versus-closed rollup, and confirmed serves links.
func TestBlueprintsProjectionReportsDeliveryAndDependencyOrder(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	// SUB-3 is declared before the item it depends on, so stored order alone
	// would render a child above its own dependency.
	anchor := materializeBlueprint(t, st, "anchor-delivery", []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "Foundation"},
		{ID: "SUB-3", Repo: "conveyor", Summary: "Depends on the surface", DependsOn: []string{"SUB-2"}},
		{ID: "SUB-2", Repo: "conveyor", Summary: "Surface", DependsOn: []string{"SUB-1"}},
		{ID: "SUB-4", Repo: "conveyor", Summary: "Independent"},
	})
	intent, err := st.CreatePlanningSession(ctx, core.PlanningSession{
		ID: "session-intent", Title: "Define retry intent",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.CreateRequirement(ctx, core.Requirement{
		ID: "req-retries", Slug: "retry-behavior", Title: "Retry behavior",
	}, core.RequirementVersion{
		Content: "# Retry behavior", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Retries stay bounded."}},
		Origin: core.RequirementOriginChat, OriginSessionID: intent.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, "req-retries", 1); err != nil {
		t.Fatal(err)
	}
	// A session opened from the requirement ("Plan work") and finalized into
	// this anchor is the confirmed serves link the surface renders.
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{
		ID: "session-anchor", Title: "Plan bounded retries", RequirementContextID: "req-retries",
		Model: "gpt-plan", Effort: "high", ExplorationOutputTokens: 12_000,
		PrimaryRepo: "conveyor", PinnedRevisions: map[string]string{"conveyor": strings.Repeat("a", 40)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeRequirementServes(ctx, anchor.ID, "req-retries", core.RequirementServesPlanning, false); err != nil {
		t.Fatal(err)
	}
	if _, err = st.FinalizePlanningSession(ctx, store.PlanningFinalizeRequest{
		SessionID: session.ID, TaskID: anchor.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmRequirementServes(ctx, anchor.ID, "req-retries"); err != nil {
		t.Fatal(err)
	}
	// One child delivers and one closes without merging, so the rollup has to
	// keep the two apart rather than reporting "2 done".
	operations := taskops.New(st)
	first := childBySub(t, anchor, "SUB-1")
	if _, err = operations.Perform(ctx, first.ID, taskops.Command{
		Kind: core.TaskDispatchStart, ProjectStages: true, NextStage: core.StageImplement,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = operations.Perform(ctx, first.ID, taskops.Command{Kind: core.TaskGateMerge}); err != nil {
		t.Fatal(err)
	}
	if _, err = operations.Perform(ctx, first.ID, taskops.Command{Kind: core.TaskInterventionApproveReview}); err != nil {
		t.Fatal(err)
	}
	if _, err = operations.Perform(ctx, first.ID, taskops.Command{Kind: core.TaskMergeConfirm}); err != nil {
		t.Fatal(err)
	}
	second := childBySub(t, anchor, "SUB-4")
	if _, err = operations.Perform(ctx, second.ID, taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	views := listBlueprintViews(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Handler().ServeHTTP(w, authenticatedMemoryRead(server, r))
	}))

	if len(views) != 1 {
		t.Fatalf("blueprint views=%d, want 1", len(views))
	}
	view := views[0]
	if view.Task.ID != anchor.ID || view.Spec == nil || view.GoverningVersion != view.Spec.Version {
		t.Fatalf("view task=%s spec=%+v governing=%d", view.Task.ID, view.Spec, view.GoverningVersion)
	}
	order := make([]string, 0, len(view.Children))
	for _, child := range view.Children {
		order = append(order, child.OriginSubID)
	}
	want := []string{"SUB-1", "SUB-2", "SUB-3", "SUB-4"}
	for index, sub := range want {
		if index >= len(order) || order[index] != sub {
			t.Fatalf("child order=%v, want %v", order, want)
		}
	}
	if view.Children[1].Repo != "conveyor" || len(view.Children[1].DependsOn) != 1 ||
		view.Children[1].DependsOn[0] != "SUB-1" {
		t.Fatalf("child decomposition context=%+v", view.Children[1])
	}
	if view.Delivery.State != blueprintInDelivery || view.Delivery.Total != 4 ||
		view.Delivery.Merged != 1 || view.Delivery.Closed != 1 || view.Delivery.Open != 2 {
		t.Fatalf("delivery=%+v, want 1 merged and 1 closed kept apart across 4 children", view.Delivery)
	}
	if len(view.Serves) != 1 || view.Serves[0].ID != "req-retries" || view.Serves[0].Title != "Retry behavior" {
		t.Fatalf("serves=%+v, want the requirement the session was planned in", view.Serves)
	}
	if view.PlanningSession == nil || view.PlanningSession.Model != "gpt-plan" ||
		view.PlanningSession.Effort != "high" ||
		view.PlanningSession.ExplorationOutputTokens != 12_000 ||
		view.PlanningSession.PinnedRevisions["conveyor"] != strings.Repeat("a", 40) {
		t.Fatalf("planning provenance=%+v", view.PlanningSession)
	}
	materialized := false
	for _, event := range view.Events {
		if event.Kind == "blueprint.materialized" {
			materialized = true
		}
	}
	if !materialized {
		t.Fatalf("blueprint timeline is missing materialization: %+v", view.Events)
	}
}

func TestBlueprintServesMutationRoutesAreRetired(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}}})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	anchor := materializeBlueprint(t, st, "anchor-serves", []decompositionFixture{{ID: "SUB-1", Repo: "conveyor", Summary: "Deliver"}})
	createRequirement := func(id string) {
		t.Helper()
		if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{
			Content: "# Intent for " + id + ".", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The blueprint serves " + id + "."}},
			Origin: core.RequirementOriginChat, OriginSessionID: "session-" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	createRequirement("req-one")
	createRequirement("req-two")
	createRequirement("req-dismissed")
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := server.Handler()
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	base := "/v1/blueprints/" + anchor.ID + "/requirements/"
	for _, suffix := range []string{"/serves", "/serves/confirm", "/serves/dismiss"} {
		response := post(base+"req-one"+suffix, `{}`)
		if response.Code != http.StatusNotFound {
			t.Fatalf("retired route %s status=%d body=%s", suffix, response.Code, response.Body.String())
		}
	}
}

// Completion and cancellation are both `closed` on the task; only the
// blueprint.closed audit event says delivery finished.
func TestBlueprintDeliveryDistinguishesCompletionFromCancellation(t *testing.T) {
	cancelled := core.Task{
		ID: "anchor-cancelled", State: core.TaskClosed,
		Children: []core.TaskRelation{
			{ID: "child-1", State: core.TaskMerged},
			{ID: "child-2", State: core.TaskClosed},
		},
	}
	delivery := blueprintDeliveryOf(cancelled, []core.Event{{Kind: "task.state_changed"}})
	if delivery.State != blueprintCancelled || delivery.Merged != 1 || delivery.Closed != 1 {
		t.Fatalf("cancelled delivery=%+v", delivery)
	}
	completed := blueprintDeliveryOf(cancelled, []core.Event{{Kind: "blueprint.closed"}})
	if completed.State != blueprintCompleted {
		t.Fatalf("completed delivery=%+v", completed)
	}
	open := blueprintDeliveryOf(core.Task{
		ID: "anchor-open", State: core.TaskQueued,
		Children: []core.TaskRelation{{ID: "child-1", State: core.TaskRunning}},
	}, nil)
	if open.State != blueprintInDelivery || open.Open != 1 {
		t.Fatalf("open delivery=%+v", open)
	}
}

// Materialization reuses a child whenever a revision keeps its sub id, so the
// governing version cannot be read off the children and the decomposition has
// to claim them by sub id. Both revision shapes are covered: one that reuses
// every child, and one that adds a child depending on a reused one.
func TestBlueprintsProjectionFollowsRevisedGoverningSpec(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo",
		Repos:     []config.Repo{{Name: "conveyor", Base: "main"}, {Name: "auxiliary", Base: "release"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	v1Items := []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "Foundation"},
		{ID: "SUB-2", Repo: "conveyor", Summary: "Surface", DependsOn: []string{"SUB-1"}},
	}
	anchor := materializeBlueprint(t, st, "anchor-revised", v1Items)
	for _, child := range anchor.Children {
		if child.OriginSpecVersion != 1 {
			t.Fatalf("v1 child=%+v, want origin version 1", child)
		}
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Handler().ServeHTTP(w, authenticatedMemoryRead(server, r))
	})

	// A revision that reuses every child: no child records version 2, so a
	// child-derived governing version would report 1 and lose the decomposition.
	v2Items := []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "Foundation, revised"},
		{ID: "SUB-2", Repo: "conveyor", Summary: "Surface, revised", DependsOn: []string{"SUB-1"}},
	}
	v2, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: anchor.ID, Content: "# Blueprint v2", Decomposition: core.JSONPayload(v2Items),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ApproveSpecVersionAndMaterialize(ctx, anchor.ID, v2.Version); err != nil {
		t.Fatal(err)
	}
	revised := listBlueprintViews(t, handler)[0]
	if revised.GoverningVersion != v2.Version {
		t.Fatalf("governing version=%d, want %d", revised.GoverningVersion, v2.Version)
	}
	if len(revised.Children) != 2 {
		t.Fatalf("revised children=%+v, want both reused children", revised.Children)
	}
	if revised.Children[0].OriginSubID != "SUB-1" || revised.Children[0].Summary != "Foundation, revised" {
		t.Fatalf("reused child lost its governing summary: %+v", revised.Children[0])
	}
	if revised.Children[1].OriginSubID != "SUB-2" || len(revised.Children[1].DependsOn) != 1 ||
		revised.Children[1].DependsOn[0] != "SUB-1" {
		t.Fatalf("reused child lost its governing dependency metadata: %+v", revised.Children[1])
	}
	if revised.Spec == nil || len(revised.Spec.MaterializedChildren) != 2 {
		t.Fatalf("governing spec children=%+v, want both reused children claimed", revised.Spec)
	}

	// An expansion whose new child depends on a reused one: ordering by origin
	// version would put the newest child first, above its own dependency.
	v3Items := append(append([]decompositionFixture(nil), v2Items...), decompositionFixture{
		ID: "SUB-3", Repo: "auxiliary", Summary: "New worker", DependsOn: []string{"SUB-1"},
	})
	v3, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: anchor.ID, Content: "# Blueprint v3", Decomposition: core.JSONPayload(v3Items),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ApproveSpecVersionAndMaterialize(ctx, anchor.ID, v3.Version); err != nil {
		t.Fatal(err)
	}
	expanded := listBlueprintViews(t, handler)[0]
	if expanded.GoverningVersion != v3.Version {
		t.Fatalf("governing version=%d, want %d", expanded.GoverningVersion, v3.Version)
	}
	order := make([]string, 0, len(expanded.Children))
	for _, child := range expanded.Children {
		order = append(order, child.OriginSubID)
	}
	want := []string{"SUB-1", "SUB-2", "SUB-3"}
	for index, sub := range want {
		if index >= len(order) || order[index] != sub {
			t.Fatalf("child order=%v, want %v", order, want)
		}
	}
	newest := expanded.Children[2]
	if newest.Repo != "auxiliary" || newest.Summary != "New worker" ||
		len(newest.DependsOn) != 1 || newest.DependsOn[0] != "SUB-1" {
		t.Fatalf("new child metadata=%+v", newest)
	}
	if expanded.Children[0].Summary != "Foundation, revised" {
		t.Fatalf("reused child did not follow the governing revision: %+v", expanded.Children[0])
	}
	if expanded.Delivery.Total != 3 || expanded.Delivery.Open != 3 {
		t.Fatalf("delivery=%+v, want three open children", expanded.Delivery)
	}
}

// A draft created after approval has materialized nothing, so the surface
// keeps rendering the approved blueprint — body, dependency order, and
// per-child metadata included — rather than following the proposal.
func TestBlueprintsProjectionIgnoresUnapprovedDraft(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	anchor := materializeBlueprint(t, st, "anchor-draft", []decompositionFixture{
		{ID: "SUB-1", Repo: "conveyor", Summary: "Foundation"},
		{ID: "SUB-2", Repo: "conveyor", Summary: "Surface", DependsOn: []string{"SUB-1"}},
	})
	// A revision the spec gate has not approved: it proposes dropping SUB-2
	// and renaming SUB-1, so following it would corrupt the delivered view.
	if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: anchor.ID, Content: "# Blueprint draft", Decomposition: core.JSONPayload(
			[]decompositionFixture{{ID: "SUB-9", Repo: "conveyor", Summary: "Proposed replacement"}}),
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	view := listBlueprintViews(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Handler().ServeHTTP(w, authenticatedMemoryRead(server, r))
	}))[0]

	if view.GoverningVersion != 1 || view.Spec == nil || view.Spec.Version != 1 || !view.Spec.Approved {
		t.Fatalf("governing=%d spec=%+v, want the approved v1", view.GoverningVersion, view.Spec)
	}
	if view.Spec.Content != "# Blueprint\n\nDeliver bounded retries." {
		t.Fatalf("rendered spec body=%q, want the approved blueprint", view.Spec.Content)
	}
	if len(view.Children) != 2 || view.Children[0].OriginSubID != "SUB-1" ||
		view.Children[1].OriginSubID != "SUB-2" {
		t.Fatalf("children=%+v, want the approved decomposition in dependency order", view.Children)
	}
	if view.Children[1].Summary != "Surface" || len(view.Children[1].DependsOn) != 1 ||
		view.Children[1].DependsOn[0] != "SUB-1" {
		t.Fatalf("draft cost the children their governing metadata: %+v", view.Children[1])
	}
}

func TestBlueprintsProjectionIsEmptyWithoutAnchors(t *testing.T) {
	st := store.NewMemoryWithConfig(&config.Config{
		Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := st.CreateTask(ctx, core.Task{
		ID: "solo-task", Workspace: "demo", Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-solo-task", State: core.TaskQueued, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	if views := listBlueprintViews(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Handler().ServeHTTP(w, authenticatedMemoryRead(server, r))
	})); len(views) != 0 {
		t.Fatalf("blueprint views=%+v, want none", views)
	}
}

// blueprintHistoryStore records the reads of one blueprint page in call order
// with the IDs each selects, and fails the read that failing names.
type blueprintHistoryStore struct {
	*taskDetailCountingStore
	log          []string
	requirements []string
	owners       []store.ArtifactOwners
	tasks        [][]string
	failing      string
	failure      error
}

func newBlueprintHistoryStore() *blueprintHistoryStore {
	return &blueprintHistoryStore{taskDetailCountingStore: newTaskDetailCountingStore(store.NewMemory())}
}

func (s *blueprintHistoryStore) read(name string) error {
	s.log = append(s.log, name)
	if s.failing == name {
		return s.failure
	}
	return nil
}

func (s *blueprintHistoryStore) restart() map[string]int {
	s.log, s.requirements, s.owners, s.tasks = nil, nil, nil, nil
	return s.reset()
}

func (s *blueprintHistoryStore) ListBlueprintPage(ctx context.Context, page store.PageQuery) ([]core.Task, int, error) {
	if err := s.read("anchors"); err != nil {
		return nil, 0, err
	}
	return s.taskDetailCountingStore.ListBlueprintPage(ctx, page)
}

func (s *blueprintHistoryStore) ListBlueprintLinks(ctx context.Context, ids []string) ([]core.RequirementServesLink, error) {
	if err := s.read("links"); err != nil {
		return nil, err
	}
	s.tasks = append(s.tasks, slices.Clone(ids))
	return s.taskDetailCountingStore.ListBlueprintLinks(ctx, ids)
}

func (s *blueprintHistoryStore) ListBlueprintRequirements(ctx context.Context, ids []string) ([]core.Requirement, error) {
	if err := s.read("requirements"); err != nil {
		return nil, err
	}
	s.requirements = append(s.requirements, ids...)
	return s.taskDetailCountingStore.ListBlueprintRequirements(ctx, ids)
}

func (s *blueprintHistoryStore) ListArtifactsForOwners(ctx context.Context, owners store.ArtifactOwners) ([]core.Artifact, error) {
	if err := s.read("artifacts"); err != nil {
		return nil, err
	}
	s.owners = append(s.owners, owners)
	s.count("ListArtifactsForOwners")
	return s.taskDetailCountingStore.ListArtifactsForOwners(ctx, owners)
}

func (s *blueprintHistoryStore) ListBlueprintSessions(ctx context.Context, ids []string) ([]core.PlanningSession, error) {
	if err := s.read("sessions"); err != nil {
		return nil, err
	}
	s.tasks = append(s.tasks, slices.Clone(ids))
	return s.taskDetailCountingStore.ListBlueprintSessions(ctx, ids)
}

func (s *blueprintHistoryStore) ListEvents(ctx context.Context, id string) ([]core.Event, error) {
	if s.failing == "events" {
		return nil, s.failure
	}
	return s.taskDetailCountingStore.ListEvents(ctx, id)
}

func (s *blueprintHistoryStore) GetApprovedSpecVersion(ctx context.Context, id string) (core.SpecVersion, bool, error) {
	if s.failing == "plan" {
		return core.SpecVersion{}, false, s.failure
	}
	return s.taskDetailCountingStore.GetApprovedSpecVersion(ctx, id)
}

// blueprintHistoryAnchors stores count tasks with one child each and returns
// their IDs newest first. The two oldest share a creation time.
func blueprintHistoryAnchors(t *testing.T, ctx context.Context, st store.Store, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		n := count - i
		ids[i] = fmt.Sprintf("anchor-%03d", n)
		if n <= 2 {
			// Equal times are in ascending ID order.
			ids[i] = fmt.Sprintf("anchor-%03d", 3-n)
		}
		for _, task := range []core.Task{{ID: ids[i]}, {ID: ids[i] + "-child", ParentTaskID: ids[i], OriginSpecVersion: 1, OriginSubID: "SUB-1"}} {
			task.Workspace, task.Repo, task.BaseBranch, task.Branch, task.State = "demo", "conveyor", "main", "conveyor/"+task.ID, core.TaskQueued
			task.CreatedAt = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(max(n, 2)) * time.Minute)
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
		}
	}
	return ids
}

func blueprintHistoryContext(t *testing.T) context.Context {
	t.Helper()
	return store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "corpus-window-operator", Role: core.ActorHuman}), "demo")
}

func blueprintHistoryPage(t *testing.T, server *Server, query string) ([]blueprintView, http.Header) {
	t.Helper()
	response := corpusPageGet(server, "/v1/blueprints", query, "token")
	var views []blueprintView
	if err := json.Unmarshal(response.Body.Bytes(), &views); response.Code != http.StatusOK || err != nil {
		t.Fatalf("%q: status %d, body %.200q, err %v", query, response.Code, response.Body, err)
	}
	return views, response.Header()
}

// blueprintCrateStore serves tasks that hold a crate whose name cannot be read.
type blueprintCrateStore struct {
	crateBackend
	failure error
	reads   int
}

func (s *blueprintCrateStore) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	s.reads++
	if s.failure != nil {
		return nil, s.failure
	}
	return s.crateBackend.CrateNames(ctx, ids)
}

// TestBlueprintHistoryPage: GET /v1/blueprints serves 101 anchors one page at a
// time and leaves out a task with no child. Any failed read of a page answers
// the generic 500 with no paging header (DEC-197 rule 5; component-http-api
// invariant 19).
func TestBlueprintHistoryPage(t *testing.T) {
	requireCorpusWindow(t, corpusWindowRoute{
		name: "blueprints", path: "/v1/blueprints", reads: []string{"ListBlueprintPage"}, key: corpusWindowRowKey("task.id"),
		seed: func(t *testing.T, ctx context.Context, st store.Store) []string {
			leaf := core.Task{ID: "leaf", Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/leaf", State: core.TaskQueued, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, leaf); err != nil {
				t.Fatal(err)
			}
			return blueprintHistoryAnchors(t, ctx, st, corpusWindowRowCount)
		},
	})

	st := newBlueprintHistoryStore()
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	requireCorpusPageAnswer(t, "no blueprint", corpusPageGet(server, "/v1/blueprints", "", "token"), nil,
		corpusArrayPageAnswer{status: http.StatusOK, body: "[]\n", paging: []string{"0", "100", "0"}})
	if !slices.Equal(st.log, []string{"anchors"}) {
		t.Fatalf("an empty page reads %v, want the anchors only", st.log)
	}
	ctx := blueprintHistoryContext(t)
	blueprintHistoryAnchors(t, ctx, st, 1)
	for _, name := range []string{"anchors", "links", "requirements", "artifacts", "sessions", "events", "plan"} {
		st.failing = ""
		if views, header := blueprintHistoryPage(t, server, ""); len(views) != 1 || header.Get("X-Conveyor-Total") != "1" {
			t.Fatalf("control of %s: %d blueprints of %s, want 1 of 1", name, len(views), header.Get("X-Conveyor-Total"))
		}
		requireHistoryPageFailure(t, "failed "+name, func(failure error) *httptest.ResponseRecorder {
			st.failing, st.failure = name, failure
			return corpusPageGet(server, "/v1/blueprints", "", "token")
		})
	}

	// The crate names are read after the views and before the paging headers.
	named := &blueprintCrateStore{crateBackend: store.NewMemory().(crateBackend)}
	crate, err := named.CreateCrate(ctx, store.CrateInput{Name: "Named crate"})
	if err != nil {
		t.Fatal(err)
	}
	anchor := blueprintHistoryAnchors(t, ctx, named, 1)[0]
	if _, err = named.SetTaskCrate(ctx, anchor, crate.ID, nil); err != nil {
		t.Fatal(err)
	}
	server = NewServer(named)
	server.Workspace, server.BearerToken = "demo", "token"
	views, header := blueprintHistoryPage(t, server, "")
	if len(views) != 1 || views[0].Task.Crate == nil || views[0].Task.Crate.Name != "Named crate" || header.Get("X-Conveyor-Total") != "1" || named.reads != 1 {
		t.Fatalf("blueprints %+v of %s after %d name reads, want the crate name after one read", views, header.Get("X-Conveyor-Total"), named.reads)
	}
	requireHistoryPageFailure(t, "failed crate names", func(failure error) *httptest.ResponseRecorder {
		named.failure = failure
		return corpusPageGet(server, "/v1/blueprints", "", "token")
	})
}

// TestBlueprintHistoryScope: with 201 anchors, a page reads the links,
// requirements, artifacts, and sessions of its own anchors, and never the whole
// workspace. Every anchor is on exactly one of two pages, and the last one's
// task read still answers.
func TestBlueprintHistoryScope(t *testing.T) {
	st, ctx := newBlueprintHistoryStore(), blueprintHistoryContext(t)
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	anchors := blueprintHistoryAnchors(t, ctx, st, 201)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"req-history-a", "req-history-b", "req-history-c", "req-history-d", "req-history-last", "req-history-unserved"} {
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: "Title of " + id}, core.RequirementVersion{Content: "# Title of " + id, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}})
		must(err)
		_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
		must(err)
	}
	first, last := anchors[0], anchors[200]
	for _, link := range []struct {
		task, requirement string
		confirm           bool
	}{
		{first, "req-history-c", true}, {first, "req-history-b", false}, {first, "req-history-a", true}, {first, "req-history-d", false},
		{last, "req-history-last", true},
	} {
		_, err := st.ProposeRequirementServes(ctx, link.task, link.requirement, core.RequirementServesPlanning, link.confirm)
		must(err)
	}
	_, err := st.DismissRequirementServes(ctx, first, "req-history-d")
	must(err)
	must(st.ArchiveRequirement(ctx, "req-history-c", "operator", nil))
	for _, session := range []struct{ id, task string }{{"session-older", first}, {"session-newer", first}, {"session-last", last}} {
		_, err = st.CreatePlanningSession(ctx, core.PlanningSession{ID: session.id, Title: session.id, Goal: core.PlanningGoalBlueprint})
		must(err)
		_, err = st.FinalizePlanningSession(ctx, store.PlanningFinalizeRequest{SessionID: session.id, TaskID: session.task})
		must(err)
	}
	for _, owner := range []string{first, last} {
		_, err = st.CreateArtifact(ctx, core.Artifact{Name: "file-" + owner, ContentType: "text/plain", TaskID: owner}, []byte(owner))
		must(err)
	}
	// The second anchor has two more children, stored out of order.
	for _, child := range []struct{ parent, id, sub string }{{anchors[1], "extra-b", "SUB-3"}, {anchors[1], "extra-a", "SUB-2"}} {
		must(st.CreateTask(ctx, core.Task{ID: child.id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/" + child.id, State: core.TaskQueued,
			CreatedAt: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), ParentTaskID: child.parent, OriginSpecVersion: 1, OriginSubID: child.sub}))
	}

	// The recorder sees each whole-workspace read when one happens.
	st.restart()
	wholeReads := []string{"ListTasks", "ListRequirementServes", "ListTaskContextProposals", "ListRequirements", "ListArtifacts", "ListPlanningSessions"}
	_, err = st.ListTasks(ctx)
	must(err)
	_, err = st.ListRequirementServes(ctx)
	must(err)
	_, err = st.ListTaskContextProposals(ctx, "", "")
	must(err)
	_, err = st.ListRequirements(ctx, false)
	must(err)
	_, err = st.ListArtifacts(ctx)
	must(err)
	_, err = st.ListPlanningSessions(ctx)
	must(err)
	calls := st.restart()
	for _, name := range wholeReads {
		if calls[name] != 1 {
			t.Fatalf("recorder saw %v, want %s once", calls, name)
		}
	}

	served := []string{}
	for _, page := range []struct {
		query        string
		anchors      []string
		requirements []string
	}{
		{"limit=1", anchors[:1], []string{"req-history-a", "req-history-c"}},
		{"limit=100", anchors[:100], []string{"req-history-a", "req-history-c"}},
		{"limit=200", anchors[:200], []string{"req-history-a", "req-history-c"}},
		{"limit=200&offset=200", anchors[200:], []string{"req-history-last"}},
	} {
		st.restart()
		views, header := blueprintHistoryPage(t, server, page.query)
		log, requirements, owners, tasks := st.log, st.requirements, st.owners, st.tasks
		calls := st.restart()
		ids := make([]string, len(views))
		for i, view := range views {
			ids[i] = view.Task.ID
		}
		if !slices.Equal(ids, page.anchors) || header.Get("X-Conveyor-Total") != "201" {
			t.Fatalf("%s: %d blueprints %v of %s, want %d %v of 201", page.query, len(ids), ids, header.Get("X-Conveyor-Total"), len(page.anchors), page.anchors)
		}
		if strings.HasPrefix(page.query, "limit=200") {
			served = append(served, ids...)
		}
		if !slices.Equal(log, []string{"anchors", "links", "requirements", "artifacts", "sessions"}) {
			t.Fatalf("%s: reads %v, want the links before the requirements they name", page.query, log)
		}
		if !slices.Equal(requirements, page.requirements) {
			t.Fatalf("%s: requirements read %v, want %v", page.query, requirements, page.requirements)
		}
		if len(owners) != 1 || !slices.Equal(owners[0].TaskIDs, page.anchors) || len(owners[0].RequirementIDs)+len(owners[0].SessionIDs) != 0 {
			t.Fatalf("%s: artifact owners %+v, want the page's anchors", page.query, owners)
		}
		if len(tasks) != 2 || !slices.Equal(tasks[0], page.anchors) || !slices.Equal(tasks[1], page.anchors) {
			t.Fatalf("%s: link and session reads name %v, want the page's anchors", page.query, tasks)
		}
		want := map[string]int{"ListBlueprintPage": 1, "ListBlueprintLinks": 1, "ListBlueprintRequirements": 1, "ListArtifactsForOwners": 1, "ListBlueprintSessions": 1,
			"ListEvents": len(page.anchors), "GetApprovedSpecVersion": len(page.anchors)}
		if !maps.Equal(calls, want) {
			t.Fatalf("%s: store reads %v, want %v", page.query, calls, want)
		}
	}
	slices.Sort(served)
	if len(served) != 201 || len(slices.Compact(served)) != 201 {
		t.Fatalf("two pages of 200 serve %d blueprints, want 201 distinct ones", len(served))
	}

	views, _ := blueprintHistoryPage(t, server, "limit=2")
	view := views[0]
	links := []string{}
	for _, link := range view.RequirementLinks {
		links = append(links, link.RequirementID+" "+string(link.State))
	}
	if want := []string{"req-history-a confirmed", "req-history-b proposed", "req-history-c confirmed", "req-history-d dismissed"}; !slices.Equal(links, want) {
		t.Fatalf("links %v, want %v", links, want)
	}
	if want := []blueprintRequirementRef{{ID: "req-history-a", Slug: "req-history-a", Title: "Title of req-history-a"}}; !slices.Equal(view.Serves, want) {
		t.Fatalf("serves %+v, want %+v without the archived requirement", view.Serves, want)
	}
	// The older session of a task wins, as it always did.
	if view.PlanningSession == nil || view.PlanningSession.ID != "session-older" || len(view.Artifacts) != 1 || view.Artifacts[0].DownloadURL == "" {
		t.Fatalf("session %+v and artifacts %+v, want the older session and one file", view.PlanningSession, view.Artifacts)
	}
	children := []string{}
	for _, child := range views[1].Children {
		children = append(children, child.ID)
	}
	if want := []string{anchors[1] + "-child", "extra-a", "extra-b"}; !slices.Equal(children, want) || len(view.Children) != 1 {
		t.Fatalf("children %v and %+v, want %v and one", children, view.Children, want)
	}

	// The blueprint page of the dashboard reads the anchor from the last page
	// and its task.
	final, _ := blueprintHistoryPage(t, server, "limit=200&offset=200")
	detail := ownedRouteGet(t, server, "/v1/tasks/"+last+"?workspace_id=demo")
	var task core.Task
	if err := json.Unmarshal(detail.Body.Bytes(), &task); detail.Code != http.StatusOK || err != nil || task.ID != last {
		t.Fatalf("task read of the last anchor: status %d, task %q, err %v", detail.Code, task.ID, err)
	}
	if len(final) != 1 || final[0].Task.ID != last || final[0].PlanningSession == nil || final[0].PlanningSession.ID != "session-last" || len(final[0].Serves) != 1 {
		t.Fatalf("last page %+v, want the last anchor with its session and requirement", final)
	}
}
