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
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const taskMapTestBody = "TASK-MAP-HANDLER-BODY-SENTINEL"

// taskMapTestFixture seeds one workspace: an open conveyor task depending on
// a merged and a closed task, an open app task, and an unrelated merged task,
// with requirement attachments on each.
type taskMapTestFixture struct {
	openConveyor, openApp, depMerged, depClosed, unrelated string
	requirement                                            string
}

func seedTaskMap(t *testing.T, ctx context.Context, st store.Store, workspace string) taskMapTestFixture {
	t.Helper()
	ctx = store.WithActor(store.WithWorkspace(ctx, workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
	created := time.Now().UTC().Add(-time.Hour)
	newTask := func(title, repo string, dependencies ...string) string {
		t.Helper()
		id := workspace + "-" + core.NewTaskID()
		created = created.Add(time.Second)
		task := core.Task{ID: id, Workspace: workspace, Repo: repo, BaseBranch: "main", Branch: "conveyor/task-" + id, Title: title, Body: taskMapTestBody, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: created}
		if err := st.CreateTaskWithDependencies(ctx, task, dependencies); err != nil {
			t.Fatal(err)
		}
		return id
	}
	requirementID := "req-map-" + workspace
	_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: requirementID, Title: "Map " + workspace}, core.RequirementVersion{Content: "# Map " + workspace, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The map counts tasks."}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirementID, version.Version); err != nil {
		t.Fatal(err)
	}
	f := taskMapTestFixture{requirement: requirementID}
	f.depMerged = newTask("merged dependency", "app")
	f.depClosed = newTask("closed dependency", "conveyor")
	f.openConveyor = newTask("open conveyor", "conveyor", f.depMerged, f.depClosed)
	f.openApp = newTask("open app", "app")
	f.unrelated = newTask("unrelated merged", "conveyor")
	for _, id := range []string{f.openConveyor, f.openApp, f.depMerged, f.unrelated, f.depClosed} {
		if _, err = st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirementID}}}); err != nil {
			t.Fatal(err)
		}
	}
	plane := taskops.New(st)
	for id, command := range map[string]core.TaskCommand{f.depMerged: core.TaskMergeRecover, f.unrelated: core.TaskMergeRecover, f.depClosed: core.TaskCancel} {
		if _, err = plane.Perform(ctx, id, taskops.Command{Kind: command}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

type taskMapWire struct {
	Tasks []struct {
		ID                   string             `json:"id"`
		Repo                 string             `json:"repo"`
		State                core.TaskState     `json:"state"`
		LastEventAt          time.Time          `json:"last_event_at"`
		NextAction           nextaction.Compact `json:"next_action"`
		DependsOn            []string           `json:"depends_on"`
		BlockingTaskIDs      []string           `json:"blocking_task_ids"`
		UnsatisfiableTaskIDs []string           `json:"unsatisfiable_task_ids"`
		Requirements         []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"requirements"`
	} `json:"tasks"`
	Requirements []struct {
		ID              string `json:"id"`
		Title           string `json:"title"`
		OpenTaskCount   int    `json:"open_task_count"`
		MergedTaskCount int    `json:"merged_task_count"`
		TotalTaskCount  int    `json:"total_task_count"`
	} `json:"requirements"`
	HiddenDependencies []taskMapHiddenDependency `json:"hidden_dependencies"`
	StatusLabels       []taskMapStatusLabel      `json:"status_labels"`
	LegendGroups       []taskMapLegendGroup      `json:"legend_groups"`

	FinishedTaskCount    *int  `json:"finished_task_count"`
	FinishedTasksOmitted *bool `json:"finished_tasks_omitted"`
}

// taskMapTestArrays decodes an answer's arrays, after checking that it holds
// exactly the envelope's fields: the five arrays, and both finished fields
// when the query includes finished tasks.
func taskMapTestArrays(t *testing.T, query string, body []byte) map[string][]map[string]json.RawMessage {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("%s decode envelope: %v body=%s", query, err, body)
	}
	arrays := []string{"hidden_dependencies", "legend_groups", "requirements", "status_labels", "tasks"}
	want := slices.Clone(arrays)
	if strings.Contains(query, "include_finished=true") {
		want = append(want, "finished_task_count", "finished_tasks_omitted")
		slices.Sort(want)
	}
	if keys := mapKeys(envelope); !slices.Equal(keys, want) {
		t.Fatalf("%s envelope keys=%v want %v", query, keys, want)
	}
	out := make(map[string][]map[string]json.RawMessage, len(arrays))
	for _, name := range arrays {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(envelope[name], &items); err != nil || items == nil {
			t.Fatalf("%s decode %s array: %v body=%s", query, name, err, body)
		}
		out[name] = items
	}
	return out
}

// The words the map prints, in served order.
var (
	wantTaskMapStatusLabels = []taskMapStatusLabel{
		{"blocked", "Blocked"}, {"plan_gate", "Plan gate"}, {"merge_gate", "Merge gate"}, {"needs_you", "Needs you"},
		{"running", "Running"}, {"ready", "Ready"}, {"parked", "Parked"},
	}
	wantTaskMapLegendGroups = []taskMapLegendGroup{
		{"needs_you", "Needs you", "needs_you"}, {"working", "Working", "running"}, {"queued", "Queued", "ready"},
		{"blocked", "Blocked", "blocked"}, {"finished", "Finished", "merged"},
	}
)

const taskMapTestEvent = "TASK-MAP-HANDLER-EVENT-SENTINEL"

// The task map answers one compact envelope per req-board-map AC-3.1: the
// strict field allowlist, both finished-task scopes, the repository filter
// with its alias, counts independent of the filters, the shared compact next
// action, and the map's own words: each hidden dependency's label and the
// status and legend labels (DEC-276).
func TestTaskMapEnvelopeScopesAndFilters(t *testing.T) {
	t.Run("history", testTaskMapHistory)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	st := store.NewMemory()
	f := seedTaskMap(t, ctx, st, "demo")
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	server.Credentials = staticCredentialVerifier{"token": {ID: "pat_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
	call := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-map?workspace_id=demo"+query, nil)))
		return response
	}
	read := func(query string, want ...string) taskMapWire {
		t.Helper()
		response := call(query)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", query, response.Code, response.Body.String())
		}
		raw := response.Body.String()
		if strings.Contains(raw, taskMapTestBody) {
			t.Fatalf("%s response carried a task body: %s", query, raw)
		}
		envelope := taskMapTestArrays(t, query, response.Body.Bytes())
		allowed := []string{"blocking_task_ids", "depends_on", "id", "last_event_at", "next_action", "repo", "requirements", "state", "title", "unsatisfiable_task_ids"}
		for _, item := range envelope["tasks"] {
			if keys := mapKeys(item); !slices.Equal(keys, allowed) {
				t.Fatalf("%s task keys=%v want %v", query, keys, allowed)
			}
		}
		for _, item := range envelope["hidden_dependencies"] {
			if keys := mapKeys(item); !slices.Equal(keys, []string{"id", "label", "state", "title"}) {
				t.Fatalf("%s hidden dependency keys=%v", query, keys)
			}
		}
		var decoded taskMapWire
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, item := range decoded.Tasks {
			ids = append(ids, item.ID)
		}
		sorted := append([]string(nil), ids...)
		sort.Strings(sorted)
		sort.Strings(want)
		if !slices.Equal(sorted, want) {
			t.Fatalf("%s tasks=%v want %v", query, sorted, want)
		}
		for i := 1; i < len(decoded.Tasks); i++ {
			previous, current := decoded.Tasks[i-1], decoded.Tasks[i]
			if previous.LastEventAt.Before(current.LastEventAt) || (previous.LastEventAt.Equal(current.LastEventAt) && previous.ID > current.ID) {
				t.Fatalf("%s order %s@%s before %s@%s", query, previous.ID, previous.LastEventAt, current.ID, current.LastEventAt)
			}
		}
		if len(decoded.Requirements) != 1 || decoded.Requirements[0].ID != f.requirement || decoded.Requirements[0].OpenTaskCount != 2 || decoded.Requirements[0].MergedTaskCount != 2 || decoded.Requirements[0].TotalTaskCount != 4 {
			t.Fatalf("%s requirements=%+v", query, decoded.Requirements)
		}
		if !slices.Equal(decoded.StatusLabels, wantTaskMapStatusLabels) {
			t.Fatalf("%s status labels=%+v want %+v", query, decoded.StatusLabels, wantTaskMapStatusLabels)
		}
		if !slices.Equal(decoded.LegendGroups, wantTaskMapLegendGroups) {
			t.Fatalf("%s legend groups=%+v want %+v", query, decoded.LegendGroups, wantTaskMapLegendGroups)
		}
		return decoded
	}

	all := read("", f.openConveyor, f.openApp, f.depMerged, f.depClosed)
	opts, err := server.nextActionOptionsFor(store.WithWorkspace(ctx, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range all.Tasks {
		one, err := store.ReadNextAction(store.WithWorkspace(ctx, "demo"), st, item.ID, opts)
		if err != nil {
			t.Fatal(err)
		}
		want := nextaction.CompactFrom(one)
		if item.NextAction.Kind != want.Kind || item.NextAction.Label != want.Label || item.NextAction.Actor != want.Actor || item.NextAction.Judgment != want.Judgment || !reflect.DeepEqual(item.NextAction.BlockedBy, want.BlockedBy) {
			t.Fatalf("task %s next_action=%+v want %+v", item.ID, item.NextAction, want)
		}
		if len(item.Requirements) != 1 || item.Requirements[0].ID != f.requirement || item.Requirements[0].Title != "Map demo" {
			t.Fatalf("task %s requirements=%+v", item.ID, item.Requirements)
		}
		if item.ID == f.openConveyor {
			wantDeps := []string{f.depMerged, f.depClosed}
			sort.Strings(wantDeps)
			if !slices.Equal(item.DependsOn, wantDeps) || !slices.Equal(item.BlockingTaskIDs, []string{f.depClosed}) || !slices.Equal(item.UnsatisfiableTaskIDs, []string{f.depClosed}) {
				t.Fatalf("dependency relations=%+v", item)
			}
		}
	}
	read("&repository=app", f.openApp)
	read("&repo=app", f.openApp)
	read("&repository=conveyor", f.openConveyor, f.depClosed)
	read("&repository=app&repository=conveyor", f.openConveyor, f.openApp, f.depMerged, f.depClosed)
	read("&include_finished=true", f.openConveyor, f.openApp, f.depMerged, f.depClosed, f.unrelated)
	read("&include_finished=true&repository=conveyor", f.openConveyor, f.depClosed, f.unrelated)
	read("&include_finished=false", f.openConveyor, f.openApp, f.depMerged, f.depClosed)
	empty := call("&repository=absent")
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), `"tasks":[]`) || !strings.Contains(empty.Body.String(), `"hidden_dependencies":[],`+taskMapTestWords) {
		t.Fatalf("empty selection status=%d body=%s", empty.Code, empty.Body.String())
	}

	// One web task waits on an open, a merged, and a closed api task. The
	// filter hides all three, and the answer states each one's title, state,
	// and label, and nothing else of it.
	seedCtx := store.WithActor(store.WithWorkspace(ctx, "demo"), store.Actor{ID: "operator", Role: core.ActorHuman})
	seed := func(title, repo string, dependencies ...string) string {
		t.Helper()
		id := "demo-" + core.NewTaskID()
		task := core.Task{ID: id, Workspace: "demo", Repo: repo, BaseBranch: "main", Branch: "conveyor/task-" + id, Title: title, Body: taskMapTestBody, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
		if err := st.CreateTaskWithDependencies(seedCtx, task, dependencies); err != nil {
			t.Fatal(err)
		}
		return id
	}
	open, merged, closed := seed("open api", "api"), seed("merged api", "api"), seed("closed api", "api")
	waiting := seed("waiting web", "web", open, merged, closed)
	if err := st.AppendEvent(seedCtx, core.Event{TaskID: open, Kind: "pipeline.dispatched", ActorRole: core.ActorSystem, At: time.Now().UTC(), Payload: core.JSONPayload(map[string]any{"note": taskMapTestEvent})}); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	for id, command := range map[string]core.TaskCommand{merged: core.TaskMergeRecover, closed: core.TaskCancel} {
		if _, err := plane.Perform(seedCtx, id, taskops.Command{Kind: command}); err != nil {
			t.Fatal(err)
		}
	}
	want := []taskMapHiddenDependency{
		{open, "open api", core.TaskQueued, "Hidden by the repository filter"},
		{merged, "merged api", core.TaskMerged, "Merged"},
		{closed, "closed api", core.TaskClosed, "Closed"},
	}
	sort.Slice(want, func(i, j int) bool { return want[i].ID < want[j].ID })
	filtered := read("&repository=web", waiting)
	if !slices.Equal(filtered.HiddenDependencies, want) {
		t.Fatalf("hidden dependencies=%+v want %+v", filtered.HiddenDependencies, want)
	}
	if body := call("&repository=web").Body.String(); strings.Contains(body, taskMapTestEvent) {
		t.Fatalf("the answer carried a hidden task's event: %s", body)
	}
	if finished := read("&include_finished=true&repository=web", waiting); !slices.Equal(finished.HiddenDependencies, want) {
		t.Fatalf("hidden dependencies with Finished on=%+v want %+v", finished.HiddenDependencies, want)
	}
	both := read("&repository=web&repository=api", waiting, open, merged, closed)
	if len(both.HiddenDependencies) != 0 {
		t.Fatalf("an answer that carries every dependency hides %+v", both.HiddenDependencies)
	}
	// The body and event the answers leave out are stored.
	stored, err := st.GetTask(seedCtx, open)
	if err != nil {
		t.Fatal(err)
	}
	events, err := st.ListEvents(seedCtx, open)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Body != taskMapTestBody || !slices.ContainsFunc(events, func(event core.Event) bool { return strings.Contains(string(event.Payload), taskMapTestEvent) }) {
		t.Fatalf("the hidden task stores no sentinel: body=%q events=%d", stored.Body, len(events))
	}

	for _, query := range []string{"&include_finished=maybe", "&include_finished=", "&state=unknown"} {
		if response := call(query); response.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", query, response.Code, response.Body.String())
		}
	}
}

// taskMapHistoryStore holds two open tasks and total finished ones. The first
// finished task is the newest. With more than 100, the last two finished before
// all others: the two newest tasks depend on the merged one, and the third
// newest on the closed one.
func taskMapHistoryStore(t *testing.T, total int) store.Store {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "demo"), store.Actor{ID: "operator", Role: core.ActorHuman})
	now := time.Now().UTC().Truncate(time.Second)
	create := func(id string, state core.TaskState, at time.Time, dependencies ...string) {
		t.Helper()
		if err := st.CreateTaskWithDependencies(ctx, core.Task{ID: id, Workspace: "demo", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: "Title " + id, Body: taskMapTestBody, State: state, NextStage: core.StageImplement, CreatedAt: at}, dependencies); err != nil {
			t.Fatal(err)
		}
	}
	finishedID := func(i int) string { return fmt.Sprintf("finished-%03d", i) }
	create("open-0", core.TaskQueued, now)
	create("open-1", core.TaskRunning, now)
	var dependsOn [][]string
	old := map[string]core.TaskCommand{}
	if total > 100 {
		merged, closed := finishedID(total-2), finishedID(total-1)
		old[merged], old[closed] = core.TaskMergeRecover, core.TaskCancel
		dependsOn = [][]string{{merged}, {merged}, {closed}}
		create(merged, core.TaskQueued, now)
		create(closed, core.TaskQueued, now)
	}
	for i := range total - len(old) {
		var dependencies []string
		if i < len(dependsOn) {
			dependencies = dependsOn[i]
		}
		create(finishedID(i), core.TaskMerged, now.Add(24*time.Hour-time.Duration(i)*time.Minute), dependencies...)
	}
	plane := taskops.New(st)
	for id, command := range old {
		if _, err := plane.Perform(ctx, id, taskops.Command{Kind: command}); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// A map with finished tasks states how many the repository selection holds and
// whether it left some out, zero and false included, and a map without them
// states neither. A shown finished task's left-out dependency is one hidden
// dependency with its finished label. The map has no page: a limit and an
// offset change nothing (component-web-task-surfaces, How it works 3).
func testTaskMapHistory(t *testing.T) {
	read := func(st store.Store, query string) (taskMapWire, string) {
		t.Helper()
		server := NewServer(st)
		server.BearerToken, server.Workspace = "token", "demo"
		server.Credentials = staticCredentialVerifier{"token": {ID: "pat_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-map?workspace_id=demo"+query, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", query, response.Code, response.Body.String())
		}
		taskMapTestArrays(t, query, response.Body.Bytes())
		var decoded taskMapWire
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < len(decoded.Tasks); i++ {
			previous, current := decoded.Tasks[i-1], decoded.Tasks[i]
			if previous.LastEventAt.Before(current.LastEventAt) || (previous.LastEventAt.Equal(current.LastEventAt) && previous.ID > current.ID) {
				t.Fatalf("%s order %s@%s before %s@%s", query, previous.ID, previous.LastEventAt, current.ID, current.LastEventAt)
			}
		}
		return decoded, response.Body.String()
	}
	finishedIDs := func(got taskMapWire) []string {
		ids := []string{}
		for _, item := range got.Tasks {
			if core.TaskTerminal(item.State) {
				ids = append(ids, item.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	numbered := func(n int) []string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = fmt.Sprintf("finished-%03d", i)
		}
		return ids
	}
	check := func(name string, got taskMapWire, shown, count int, omitted bool) {
		t.Helper()
		if ids := finishedIDs(got); !slices.Equal(ids, numbered(shown)) {
			t.Fatalf("%s: finished tasks=%v want the %d newest", name, ids, shown)
		}
		if got.FinishedTaskCount == nil || got.FinishedTasksOmitted == nil {
			t.Fatalf("%s: the answer lacks a finished field", name)
		}
		if *got.FinishedTaskCount != count || *got.FinishedTasksOmitted != omitted {
			t.Fatalf("%s: finished_task_count=%d finished_tasks_omitted=%t want %d and %t", name, *got.FinishedTaskCount, *got.FinishedTasksOmitted, count, omitted)
		}
	}

	many := taskMapHistoryStore(t, 103)
	got, body := read(many, "&include_finished=true")
	check("103 finished tasks", got, 100, 103, true)
	want := []taskMapHiddenDependency{
		{"finished-101", "Title finished-101", core.TaskMerged, "Merged"},
		{"finished-102", "Title finished-102", core.TaskClosed, "Closed"},
	}
	if !slices.Equal(got.HiddenDependencies, want) {
		t.Fatalf("left-out dependencies=%+v want %+v", got.HiddenDependencies, want)
	}
	for _, item := range got.Tasks {
		dependsOn := map[string][]string{"finished-000": {"finished-101"}, "finished-001": {"finished-101"}, "finished-002": {"finished-102"}}[item.ID]
		if !slices.Equal(item.DependsOn, dependsOn) {
			t.Fatalf("%s depends_on=%v want %v", item.ID, item.DependsOn, dependsOn)
		}
	}
	if _, paged := read(many, "&include_finished=true&limit=1&offset=1"); paged != body {
		t.Fatalf("a limit and an offset changed the map:\n%s\n%s", paged, body)
	}

	got, _ = read(taskMapHistoryStore(t, 5), "&include_finished=true")
	check("5 finished tasks", got, 5, 5, false)
	got, _ = read(taskMapHistoryStore(t, 0), "&include_finished=true")
	check("no finished task", got, 0, 0, false)
	// An answer without any task states the same two fields.
	got, _ = read(many, "&include_finished=true&repository=absent")
	check("no task", got, 0, 0, false)

	for _, query := range []string{"", "&include_finished=false"} {
		off, _ := read(many, query)
		if len(off.Tasks) != 2 || off.FinishedTaskCount != nil || off.FinishedTasksOmitted != nil {
			t.Fatalf("%q: tasks=%d want the 2 open ones and no finished field", query, len(off.Tasks))
		}
	}
}

// The map read requires the workspace view capability, answers an unbound
// workspace exactly as a missing one, and never returns another workspace's
// tasks or counts (DEC-19).
func TestTaskMapAuthorizationAndWorkspaceIsolation(t *testing.T) {
	ctx := store.WithActor(t.Context(), store.SystemActor())
	st := store.NewMemory()
	demo := seedTaskMap(t, ctx, st, "demo")
	other := seedTaskMap(t, ctx, st, "other")
	members := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}, {ID: "other"}, {ID: "empty"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"viewer":   {"demo": core.WorkspaceRoleViewer, "empty": core.WorkspaceRoleViewer},
			"operator": {"demo": core.WorkspaceRoleOperator, "other": core.WorkspaceRoleOperator},
		},
	}
	server := NewServer(st)
	server.Workspaces, server.Memberships = members, members
	server.Credentials = staticCredentialVerifier{
		"viewer":   {ID: "viewer", OwnerUserID: "viewer", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		"operator": {ID: "operator", OwnerUserID: "operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
	}
	call := func(token, query string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/task-map"+query, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("", "?workspace_id=demo"); response.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call("forged", "?workspace_id=demo"); response.Code != http.StatusUnauthorized {
		t.Fatalf("invalid credential status=%d body=%s", response.Code, response.Body.String())
	}
	unbound, missing := call("viewer", "?workspace_id=other"), call("viewer", "?workspace_id=absent")
	if unbound.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || unbound.Body.String() != missing.Body.String() {
		t.Fatalf("unbound=%d/%q missing=%d/%q", unbound.Code, unbound.Body.String(), missing.Code, missing.Body.String())
	}
	viewed := call("viewer", "?workspace_id=demo&include_finished=true")
	if viewed.Code != http.StatusOK {
		t.Fatalf("viewer status=%d body=%s", viewed.Code, viewed.Body.String())
	}
	for _, id := range []string{other.openConveyor, other.openApp, other.depMerged, other.unrelated, other.requirement} {
		if strings.Contains(viewed.Body.String(), id) {
			t.Fatalf("demo map leaked %s: %s", id, viewed.Body.String())
		}
	}
	for _, id := range []string{demo.openConveyor, demo.openApp, demo.unrelated, demo.requirement} {
		if !strings.Contains(viewed.Body.String(), id) {
			t.Fatalf("demo map missing %s: %s", id, viewed.Body.String())
		}
	}
	operated := call("operator", "?workspace_id=other")
	if operated.Code != http.StatusOK || !strings.Contains(operated.Body.String(), other.openApp) || strings.Contains(operated.Body.String(), demo.openApp) {
		t.Fatalf("other map status=%d body=%s", operated.Code, operated.Body.String())
	}
	empty := call("viewer", "?workspace_id=empty")
	if empty.Code != http.StatusOK || strings.TrimSpace(empty.Body.String()) != `{"tasks":[],"requirements":[],"hidden_dependencies":[],`+taskMapTestWords+`}` {
		t.Fatalf("empty workspace status=%d body=%s", empty.Code, empty.Body.String())
	}
}

func mapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// taskMapTestWords is the status and legend labels as every answer carries
// them, an empty one included.
const taskMapTestWords = `"status_labels":[{"id":"blocked","label":"Blocked"},{"id":"plan_gate","label":"Plan gate"},{"id":"merge_gate","label":"Merge gate"},{"id":"needs_you","label":"Needs you"},{"id":"running","label":"Running"},{"id":"ready","label":"Ready"},{"id":"parked","label":"Parked"}],` +
	`"legend_groups":[{"id":"needs_you","label":"Needs you","status":"needs_you"},{"id":"working","label":"Working","status":"running"},{"id":"queued","label":"Queued","status":"ready"},{"id":"blocked","label":"Blocked","status":"blocked"},{"id":"finished","label":"Finished","status":"merged"}]`

// taskMapFailingStore answers one of the map's reads with its real data and
// an error together, so a handler that ignored the error would serve the data.
type taskMapFailingStore struct {
	store.Store
	// failing names the read, and failAt the call of it that fails.
	failing string
	failAt  int
	calls   map[string]int
	// populated records that the failing call returned data.
	populated bool
}

var errTaskMapTest = errors.New("TASK-MAP-STORE-ERROR-SENTINEL")

func (s *taskMapFailingStore) result(read string, populated bool, err error) error {
	s.calls[read]++
	if err != nil || s.failing != read || s.calls[read] != s.failAt {
		return err
	}
	s.populated = populated
	return errTaskMapTest
}

func (s *taskMapFailingStore) ListTaskMap(ctx context.Context, query store.TaskMapQuery) (store.TaskMap, error) {
	got, err := s.Store.ListTaskMap(ctx, query)
	return got, s.result("map", len(got.Tasks) > 0 && len(got.HiddenDependencies) > 0, err)
}

func (s *taskMapFailingStore) ReadActivityInputs(ctx context.Context, taskIDs []string, at time.Time) (store.ActivityInputs, error) {
	got, err := s.Store.ReadActivityInputs(ctx, taskIDs, at)
	return got, s.result("activity", len(got.Markers) > 0, err)
}

func (s *taskMapFailingStore) ListDependencyBlockers(ctx context.Context, taskIDs []string) (map[string]store.DependencyBlockers, error) {
	got, err := s.Store.ListDependencyBlockers(ctx, taskIDs)
	return got, s.result("blockers", len(got) > 0, err)
}

// A failed store read fails the whole map: the answer is the generic error,
// with no task and no store error text in it (component-web-task-surfaces
// rule 3).
func TestTaskMapFailsWhole(t *testing.T) {
	ctx := store.WithActor(t.Context(), store.SystemActor())
	st := store.NewMemory()
	f := seedTaskMap(t, ctx, st, "demo")
	call := func(failing *taskMapFailingStore) *httptest.ResponseRecorder {
		failing.Store, failing.calls = st, map[string]int{}
		server := NewServer(failing)
		server.BearerToken, server.Workspace = "token", "demo"
		server.Credentials = staticCredentialVerifier{"token": {ID: "pat_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-map?workspace_id=demo&repository=conveyor", nil)))
		return response
	}
	for _, c := range []struct {
		read   string
		failAt int
	}{
		{"map", 1},
		{"activity", 1},
		// The next-action projection reads the blockers as its input, and the
		// route then reads them for its own two arrays.
		{"blockers", 1},
		{"blockers", 2},
	} {
		good := call(&taskMapFailingStore{})
		if good.Code != http.StatusOK || !strings.Contains(good.Body.String(), f.openConveyor) || !strings.Contains(good.Body.String(), "merged dependency") {
			t.Fatalf("%s call %d: working read status=%d body=%s", c.read, c.failAt, good.Code, good.Body.String())
		}
		failing := &taskMapFailingStore{failing: c.read, failAt: c.failAt}
		response := call(failing)
		if failing.calls[c.read] != c.failAt || !failing.populated {
			t.Fatalf("%s call %d: calls=%v populated=%v, want this call to fail with data", c.read, c.failAt, failing.calls, failing.populated)
		}
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
			t.Fatalf("%s call %d: failed read status=%d body=%s", c.read, c.failAt, response.Code, response.Body.String())
		}
	}
}
