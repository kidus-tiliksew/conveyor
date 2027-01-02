package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// boardLaneRead is one store call a board request made: its name, the filter
// and page of a task selection, and the task or crate IDs of a batch read.
type boardLaneRead struct {
	name          string
	filter        store.TaskFilter
	limit, offset int
	ids           []string
}

// boardLaneStore records the reads of a board request in call order. A hook
// runs once, after the named read has answered, and a failure makes the nth
// call of a read return an error. httptest serves a request on the test
// goroutine, so no lock is needed.
type boardLaneStore struct {
	store.Store
	store.CrateStore
	reads    []boardLaneRead
	after    map[string]func()
	failures map[string]int
	failed   int
	calls    map[string]int
	// validation, when set, replaces the stored validation state, whose
	// signature covers times the store takes from the wall clock.
	validation *store.ActivityValidation
	// validated holds each validation state a request read.
	validated []store.ActivityValidation
	// hidden is a task that the finished selection leaves out, as it does for
	// a task that was reopened just before that read.
	hidden string
}

var errBoardLane = errors.New("board lane store failure text")

func (s *boardLaneStore) SupportsUnscopedActivity() bool {
	return s.Store.(store.UnscopedActivityStore).SupportsUnscopedActivity()
}

func (s *boardLaneStore) IsDurable() bool { return s.Store.IsDurable() }

func (s *boardLaneStore) record(read boardLaneRead) error {
	s.reads = append(s.reads, read)
	s.calls[read.name]++
	if s.failures[read.name] == s.calls[read.name] {
		s.failed++
		return errBoardLane
	}
	return nil
}

func (s *boardLaneStore) finish(name string) {
	if hook := s.after[name]; hook != nil {
		delete(s.after, name)
		hook()
	}
}

func (s *boardLaneStore) reset() []boardLaneRead {
	reads := s.reads
	s.reads, s.calls, s.failures, s.after, s.failed = nil, map[string]int{}, map[string]int{}, map[string]func(){}, 0
	s.validated = nil
	return reads
}

func (s *boardLaneStore) ReadActivityValidation(ctx context.Context, now time.Time) (store.ActivityValidation, error) {
	if err := s.record(boardLaneRead{name: "validation"}); err != nil {
		return store.ActivityValidation{}, err
	}
	defer s.finish("validation")
	validation, err := s.Store.ReadActivityValidation(ctx, now)
	if s.validation != nil {
		validation = *s.validation
	}
	s.validated = append(s.validated, validation)
	return validation, err
}

func (s *boardLaneStore) ListTasksFilteredWithoutBody(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	if err := s.record(boardLaneRead{name: "open", filter: filter}); err != nil {
		return nil, err
	}
	defer s.finish("open")
	return s.Store.ListTasksFilteredWithoutBody(ctx, filter)
}

func (s *boardLaneStore) ListTaskPage(ctx context.Context, query store.TaskOperationsQuery) (store.TaskPage, error) {
	if err := s.record(boardLaneRead{name: "page", filter: query.TaskFilter, limit: query.Limit, offset: query.Offset}); err != nil {
		return store.TaskPage{}, err
	}
	defer s.finish("page")
	page, err := s.Store.ListTaskPage(ctx, query)
	if s.hidden == "" {
		return page, err
	}
	page.Tasks = slices.DeleteFunc(page.Tasks, func(task core.Task) bool {
		if task.ID != s.hidden {
			return false
		}
		page.Total--
		return true
	})
	return page, err
}

func (s *boardLaneStore) ListTasksFiltered(ctx context.Context, filter store.TaskFilter) ([]core.Task, error) {
	if err := s.record(boardLaneRead{name: "unscoped", filter: filter}); err != nil {
		return nil, err
	}
	return s.Store.ListTasksFiltered(ctx, filter)
}

func (s *boardLaneStore) ReadActivityInputs(ctx context.Context, ids []string, now time.Time) (store.ActivityInputs, error) {
	if err := s.record(boardLaneRead{name: "inputs", ids: ids}); err != nil {
		return store.ActivityInputs{}, err
	}
	defer s.finish("inputs")
	return s.Store.ReadActivityInputs(ctx, ids, now)
}

func (s *boardLaneStore) ListOpenDependents(ctx context.Context, ids []string) ([]store.TaskHead, error) {
	if err := s.record(boardLaneRead{name: "dependents", ids: ids}); err != nil {
		return nil, err
	}
	return s.Store.ListOpenDependents(ctx, ids)
}

func (s *boardLaneStore) ListWorkOrdersForTasks(ctx context.Context, ids []string) ([]core.WorkOrder, error) {
	if err := s.record(boardLaneRead{name: "orders", ids: ids}); err != nil {
		return nil, err
	}
	return s.Store.ListWorkOrdersForTasks(ctx, ids)
}

func (s *boardLaneStore) ListActivityMarkersForTasks(ctx context.Context, ids []string) ([]store.ActivityMarker, error) {
	if err := s.record(boardLaneRead{name: "markers", ids: ids}); err != nil {
		return nil, err
	}
	return s.Store.ListActivityMarkersForTasks(ctx, ids)
}

func (s *boardLaneStore) CountOperatorAttention(ctx context.Context) (int, error) {
	if err := s.record(boardLaneRead{name: "attention"}); err != nil {
		return 0, err
	}
	return s.Store.CountOperatorAttention(ctx)
}

func (s *boardLaneStore) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	if err := s.record(boardLaneRead{name: "crates", ids: ids}); err != nil {
		return nil, err
	}
	return s.CrateStore.CrateNames(ctx, ids)
}

func boardLaneTrace(reads []boardLaneRead) []string {
	names := make([]string, len(reads))
	for i, read := range reads {
		names[i] = read.name
	}
	return names
}

// boardLaneBatches returns the sorted ID set of each batch read of one name.
func boardLaneBatches(reads []boardLaneRead, name string) [][]string {
	var batches [][]string
	for _, read := range reads {
		if read.name == name {
			batches = append(batches, slices.Sorted(slices.Values(read.ids)))
		}
	}
	return batches
}

type boardLaneFixture struct {
	t       *testing.T
	base    store.Store
	st      *boardLaneStore
	members *lockedMemberships
	server  *Server
	handler http.Handler
	now     time.Time
}

// newBoardLaneFixture serves the whole router over a recording memory store,
// with a member of every role in one workspace and a fixed request clock.
func newBoardLaneFixture(t *testing.T) *boardLaneFixture {
	t.Helper()
	session := newSessionIntakeFixture(t)
	f := &boardLaneFixture{t: t, base: session.store, members: session.members, server: session.server,
		now: time.Date(2026, 8, 18, 12, 0, 5, 0, time.UTC)}
	f.st = &boardLaneStore{Store: session.store, CrateStore: session.store.(store.CrateStore)}
	f.st.reset()
	f.server.Store = f.st
	f.server.nextActionClock = func() time.Time { return f.now }
	previous := activityClock
	activityClock = func() time.Time { return f.now }
	t.Cleanup(func() { activityClock = previous })
	f.handler = f.server.Handler()
	return f
}

func (f *boardLaneFixture) context(workspace string) context.Context {
	return store.WithActor(store.WithWorkspace(f.t.Context(), workspace), store.SystemActor())
}

// add stores a task of the fixture's workspace, minutes before the clock.
func (f *boardLaneFixture) add(task core.Task, minutes int) core.Task {
	f.t.Helper()
	if task.Workspace == "" {
		task.Workspace = "alpha"
	}
	if task.Title == "" {
		task.Title = "Title " + task.ID
	}
	if task.Repo == "" {
		task.Repo = "api"
	}
	task.CreatedAt = f.now.Add(-time.Duration(minutes) * time.Minute)
	if err := f.base.CreateTask(f.context(task.Workspace), task); err != nil {
		f.t.Fatal(err)
	}
	return task
}

func (f *boardLaneFixture) event(event core.Event) {
	f.t.Helper()
	if err := f.base.AppendEvent(f.context("alpha"), event); err != nil {
		f.t.Fatal(err)
	}
}

// ran gives a task a latest stage, as the job of that stage does.
func (f *boardLaneFixture) ran(taskID string, stage core.Stage) {
	f.t.Helper()
	if err := f.base.CreateJob(f.context("alpha"), core.Job{ID: taskID + "-" + string(stage), TaskID: taskID, Stage: stage, State: core.JobRunning, StartedAt: f.now.Add(-time.Minute)}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *boardLaneFixture) send(path string, change func(*http.Request)) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleOperator))
	request.Header.Set("X-Workspace-ID", "alpha")
	if change != nil {
		change(request)
	}
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	return response
}

// get reads path as the workspace's operator, with an optional validator.
func (f *boardLaneFixture) get(path, tag string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.send(path, func(r *http.Request) {
		if tag != "" {
			r.Header.Set("If-None-Match", tag)
		}
	})
}

func (f *boardLaneFixture) order(order core.WorkOrder) {
	f.t.Helper()
	order.JobID = order.ID
	if err := f.base.CreateJob(f.context("alpha"), core.Job{ID: order.JobID, TaskID: order.TaskID, Stage: order.Stage, State: core.JobRunning}); err != nil {
		f.t.Fatal(err)
	}
	if err := storetest.For(f.base).CreateWorkOrder(f.context("alpha"), order); err != nil {
		f.t.Fatal(err)
	}
}

func (f *boardLaneFixture) crate(name string) string {
	f.t.Helper()
	crate, err := f.st.CreateCrate(f.context("alpha"), store.CrateInput{Name: name})
	if err != nil {
		f.t.Fatal(err)
	}
	return crate.ID
}

func (f *boardLaneFixture) command(taskID string, kind core.TaskCommand) {
	f.t.Helper()
	if _, err := taskops.New(f.base).Perform(f.context("alpha"), taskID, taskops.Command{Kind: kind}); err != nil {
		f.t.Fatal(err)
	}
}

// classify is a covered write that no Board row shows.
func (f *boardLaneFixture) classify(taskID string) {
	f.t.Helper()
	if err := f.base.UpdateTaskClassification(f.context("alpha"), taskID, "bugfix"); err != nil {
		f.t.Fatal(err)
	}
}

// records renders every stored task, order, and event of both workspaces.
func (f *boardLaneFixture) records() string {
	f.t.Helper()
	var all []any
	for _, workspace := range []string{"alpha", "beta"} {
		ctx := f.context(workspace)
		tasks, err := f.base.ListTasksFiltered(ctx, store.TaskFilter{})
		if err != nil {
			f.t.Fatal(err)
		}
		for _, task := range tasks {
			events, err := f.base.ListEvents(ctx, task.ID)
			if err != nil {
				f.t.Fatal(err)
			}
			orders, err := f.base.ListTaskWorkOrdersStored(ctx, task.ID)
			if err != nil {
				f.t.Fatal(err)
			}
			// The memory store derives children from the child rows, in map
			// order.
			task.Children = nil
			all = append(all, task, events, orders)
		}
	}
	raw, err := json.Marshal(all)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

type boardLaneAnswer struct {
	Items  []json.RawMessage `json:"items"`
	Total  *int              `json:"total"`
	Limit  *int              `json:"limit"`
	Offset *int              `json:"offset"`
}

func (a boardLaneAnswer) ids(t *testing.T) []string {
	t.Helper()
	ids := make([]string, len(a.Items))
	for i, raw := range a.Items {
		var row struct {
			Task struct {
				ID string `json:"id"`
			} `json:"task"`
		}
		if err := json.Unmarshal(raw, &row); err != nil || row.Task.ID == "" {
			t.Fatalf("row %s: %v", raw, err)
		}
		ids[i] = row.Task.ID
	}
	return ids
}

// want requires the rows, the full count, and the page of one column.
func (a boardLaneAnswer) want(t *testing.T, label string, ids []string, total, limit, offset int) {
	t.Helper()
	if a.Items == nil || a.Total == nil || a.Limit == nil || a.Offset == nil {
		t.Fatalf("%s misses a page key: %+v", label, a)
	}
	if got := a.ids(t); !slices.Equal(got, ids) || *a.Total != total || *a.Limit != limit || *a.Offset != offset {
		t.Fatalf("%s = %v total %d limit %d offset %d, want %v total %d limit %d offset %d", label, got, *a.Total, *a.Limit, *a.Offset, ids, total, limit, offset)
	}
}

var boardLaneKeys = []string{"done", "implement", "merge", "review", "spec", "triage", "verify"}

func boardLaneAll(t *testing.T, response *httptest.ResponseRecorder) map[string]boardLaneAnswer {
	t.Helper()
	var body struct {
		Lanes map[string]boardLaneAnswer `json:"lanes"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
		t.Fatalf("all lanes status=%d body=%s", response.Code, response.Body)
	}
	if keys := slices.Sorted(maps.Keys(body.Lanes)); !slices.Equal(keys, boardLaneKeys) {
		t.Fatalf("lanes = %v, want %v", keys, boardLaneKeys)
	}
	return body.Lanes
}

func boardLaneOne(t *testing.T, response *httptest.ResponseRecorder) boardLaneAnswer {
	t.Helper()
	var body boardLaneAnswer
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
		t.Fatalf("lane status=%d body=%s", response.Code, response.Body)
	}
	return body
}

// boardLaneTagOf requires a 200 or 304 that carries a tag of the form
// "b2.<valid_until micros>.<64 hex>".
func boardLaneTagOf(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	tag := response.Header().Get("ETag")
	fields := strings.Split(strings.Trim(tag, `"`), ".")
	if !strings.HasPrefix(tag, `"`) || !strings.HasSuffix(tag, `"`) || len(fields) != 3 || fields[0] != "b2" || len(fields[2]) != 64 {
		t.Fatalf("status %d carries tag %q", response.Code, tag)
	}
	if micros, err := strconv.ParseInt(fields[1], 10, 64); err != nil || micros <= 0 {
		t.Fatalf("status %d carries tag %q with expiry %q", response.Code, tag, fields[1])
	}
	return tag
}

// boardLaneUntagged requires a whole answer with no ETag header at all.
func boardLaneUntagged(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if _, present := response.Header()["Etag"]; response.Code != http.StatusOK || present || response.Body.Len() == 0 {
		t.Fatalf("status=%d ETag present=%v (%q) body=%d bytes, want 200, no ETag, and the body", response.Code, present, response.Header().Get("ETag"), response.Body.Len())
	}
}

// stable reads path until its tag is known, then requires a 304 for it.
func (f *boardLaneFixture) stable(path string) (*httptest.ResponseRecorder, string) {
	f.t.Helper()
	response := f.get(path, "")
	if response.Code != http.StatusOK {
		f.t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body)
	}
	tag := boardLaneTagOf(f.t, response)
	if again := f.get(path, tag); again.Code != http.StatusNotModified || again.Body.Len() != 0 || again.Header().Get("ETag") != tag {
		f.t.Fatalf("%s unchanged status=%d tag=%q body=%s, want 304 with %q", path, again.Code, again.Header().Get("ETag"), again.Body, tag)
	}
	return response, tag
}

// boardLaneTask returns a task that belongs in lane.
func boardLaneTask(lane, id string) core.Task {
	task := core.Task{ID: id}
	switch lane {
	case "triage":
		task.State, task.NextStage = core.TaskParked, core.StageSpec
	case "spec":
		task.State, task.NextStage = core.TaskQueued, core.StageSpec
	case "implement":
		task.State, task.NextStage = core.TaskQueued, core.StageImplement
	case "verify":
		task.State, task.NextStage = core.TaskRunning, core.StageVerify
	case "review":
		task.State, task.NextStage = core.TaskRunning, core.StageReview
	case "merge":
		task.State, task.NextStage = core.TaskApproved, core.StageReview
	case "done":
		task.State, task.NextStage = core.TaskMerged, core.StageReview
	}
	return task
}

var boardLaneOpenKeys = []string{"triage", "spec", "implement", "verify", "review", "merge"}

// seed stores 114 unfinished tasks and 120 newer finished ones, with ties at
// one creation instant, insertion against the ID order, several owners, and a
// parent of each kind that no column may show. It returns each column's IDs in
// the order the test works out by itself.
func (f *boardLaneFixture) seed() map[string][]string {
	f.t.Helper()
	type entry struct {
		id      string
		minutes int
	}
	entries := map[string][]entry{}
	add := func(lane string, task core.Task, minutes, owner int) {
		task.Assignee = &core.TaskAssignee{UserID: fmt.Sprintf("usr_%d", owner)}
		f.add(task, minutes)
		entries[lane] = append(entries[lane], entry{task.ID, minutes})
	}
	f.add(core.Task{ID: "parent-open", State: core.TaskAwaiting, NextStage: core.StageImplement}, 1)
	f.add(core.Task{ID: "parent-done", State: core.TaskMerged}, 1)
	for i := range 114 {
		lane := boardLaneOpenKeys[i%6]
		task := boardLaneTask(lane, fmt.Sprintf("open-%03d", 113-i))
		if i < 6 {
			task.ParentTaskID = "parent-open"
		}
		add(lane, task, 1000+i/12, i%5)
	}
	for i := range 120 {
		task := boardLaneTask("done", fmt.Sprintf("done-%03d", 119-i))
		if i%2 == 1 {
			task.State = core.TaskClosed
		}
		if i == 0 {
			task.ParentTaskID = "parent-done"
		}
		add("done", task, 2+i/3, i%7)
	}
	want := map[string][]string{}
	for lane, rows := range entries {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].minutes != rows[j].minutes {
				return rows[i].minutes < rows[j].minutes
			}
			return rows[i].id < rows[j].id
		})
		for _, row := range rows {
			want[lane] = append(want[lane], row.id)
		}
	}
	return want
}

func boardLaneGunzip(t *testing.T, body []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

func TestBoardLanes(t *testing.T) {
	t.Run("All", testBoardLaneAll)
	t.Run("Empty", testBoardLaneEmpty)
	t.Run("States", testBoardLaneStates)
	t.Run("Filters", testBoardLaneFilters)
	t.Run("Anchors", testBoardLaneAnchors)
	t.Run("Bounds", testBoardLaneBounds)
	t.Run("Open", testBoardLaneOpen)
	t.Run("Done", testBoardLaneDone)
	t.Run("Counts", testBoardLaneCounts)
	t.Run("Names", testBoardLaneNames)
	t.Run("Parity", testBoardLaneParity)
	t.Run("Auth", testBoardLaneAuth)
	t.Run("Workspaces", testBoardLaneWorkspaces)
	t.Run("Singleton", testBoardLaneSingleton)
	t.Run("Trace", testBoardLaneTraces)
	t.Run("Scope", testBoardLaneScope)
	t.Run("Changes", testBoardLaneChanges)
	t.Run("Clock", testBoardLaneClock)
	t.Run("Movement", testBoardLaneMovement)
	t.Run("Failures", testBoardLaneFailures)
	t.Run("Configuration", testBoardLaneConfiguration)
	t.Run("Attention", testBoardLaneAttention)
}

// Each column has its own page and total, so 120 newer finished tasks leave
// the oldest unfinished ones in place.
func testBoardLaneAll(t *testing.T) {
	f := newBoardLaneFixture(t)
	want := f.seed()
	before := f.records()
	for _, c := range []struct {
		query string
		limit int
	}{{"", 30}, {"?limit=7", 7}, {"?limit=200", 200}} {
		response := f.get("/v1/board/lanes"+c.query, "")
		for lane, page := range boardLaneAll(t, response) {
			page.want(t, c.query+" "+lane, want[lane][:min(c.limit, len(want[lane]))], len(want[lane]), c.limit, 0)
		}
		for _, header := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
			if _, present := response.Header()[header]; present {
				t.Fatalf("the answer of seven pages carries %s", header)
			}
		}
		if got := response.Header().Get("Content-Type"); got != "application/json" || response.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatalf("headers = %v", response.Header())
		}
	}
	if len(want["done"]) != 120 || len(want["triage"]) != 19 {
		t.Fatalf("the fixture holds %d finished and %d triage tasks", len(want["done"]), len(want["triage"]))
	}
	if after := f.records(); after != before {
		t.Fatal("a board read changed a stored record")
	}
}

func testBoardLaneEmpty(t *testing.T) {
	f := newBoardLaneFixture(t)
	page := `{"items":[],"total":0,"limit":30,"offset":0}`
	parts := make([]string, len(boardLaneKeys))
	for i, lane := range boardLaneKeys {
		parts[i] = `"` + lane + `":` + page
		if got := f.get("/v1/board/lanes/"+lane, "").Body.String(); got != page+"\n" {
			t.Fatalf("empty %s = %s, want %s", lane, got, page)
		}
	}
	want := `{"lanes":{` + strings.Join(parts, ",") + "}}\n"
	if got := f.get("/v1/board/lanes", "").Body.String(); got != want {
		t.Fatalf("empty board = %s, want %s", got, want)
	}
	// One task fills one column and leaves the six others as they were.
	f.add(boardLaneTask("review", "only"), 5)
	for lane, page := range boardLaneAll(t, f.get("/v1/board/lanes", "")) {
		if lane == "review" {
			page.want(t, lane, []string{"only"}, 1, 30, 0)
		} else {
			page.want(t, lane, []string{}, 0, 30, 0)
		}
	}
}

func testBoardLaneStates(t *testing.T) {
	f := newBoardLaneFixture(t)
	f.add(boardLaneTask("implement", "queued-implement"), 10)
	f.add(boardLaneTask("spec", "queued-spec"), 20)
	f.add(boardLaneTask("review", "running-review"), 30)
	f.add(boardLaneTask("done", "merged-1"), 5)
	f.add(boardLaneTask("done", "merged-2"), 6)
	f.add(core.Task{ID: "closed-1", State: core.TaskClosed}, 7)
	queued, merged, closed := []core.TaskState{core.TaskQueued}, []core.TaskState{core.TaskMerged}, []core.TaskState{core.TaskClosed}
	finished := []core.TaskState{core.TaskMerged, core.TaskClosed}
	const all, one = "/v1/board/lanes", "/v1/board/lanes/"
	for _, c := range []struct {
		query      string
		open, page bool
		openStates []core.TaskState
		doneStates []core.TaskState
		implement  int
		spec       int
		review     int
		done       int
	}{
		{"", true, true, nil, finished, 1, 1, 1, 3},
		{"?state=", true, true, nil, finished, 1, 1, 1, 3},
		{"?state=%20", true, true, nil, finished, 1, 1, 1, 3},
		{"?state=queued", true, false, queued, nil, 1, 1, 0, 0},
		{"?state=closed", false, true, nil, closed, 0, 0, 0, 1},
		{"?state=queued&state=merged", true, true, queued, merged, 1, 1, 0, 2},
		{"?state=merged&state=closed", false, true, nil, finished, 0, 0, 0, 3},
	} {
		check := func(path string, open, page bool) *httptest.ResponseRecorder {
			t.Helper()
			f.st.reset()
			response := f.get(path+c.query, "")
			reads := f.st.reset()
			var opened, paged int
			for _, read := range reads {
				switch read.name {
				case "open":
					opened++
					if !read.filter.Open || !read.filter.ExcludeBlueprintAnchors || !slices.Equal(read.filter.States, c.openStates) {
						t.Fatalf("%s%s open filter = %+v, want states %v", path, c.query, read.filter, c.openStates)
					}
				case "page":
					paged++
					if read.filter.Open || !read.filter.ExcludeBlueprintAnchors || !slices.Equal(read.filter.States, c.doneStates) {
						t.Fatalf("%s%s finished filter = %+v, want states %v", path, c.query, read.filter, c.doneStates)
					}
				}
			}
			if opened != map[bool]int{true: 1}[open] || paged != map[bool]int{true: 1}[page] {
				t.Fatalf("%s%s reads = %v, want open %v and finished page %v", path, c.query, boardLaneTrace(reads), open, page)
			}
			return response
		}
		lanes := boardLaneAll(t, check(all, c.open, c.page))
		single := map[string]boardLaneAnswer{
			"implement": boardLaneOne(t, check(one+"implement", c.open, false)),
			"done":      boardLaneOne(t, check(one+"done", false, c.page)),
		}
		for lane, total := range map[string]int{"triage": 0, "spec": c.spec, "implement": c.implement, "verify": 0, "review": c.review, "merge": 0, "done": c.done} {
			if *lanes[lane].Total != total || len(lanes[lane].Items) != total {
				t.Fatalf("%q lane %s total %d with %d rows, want %d", c.query, lane, *lanes[lane].Total, len(lanes[lane].Items), total)
			}
			if page, read := single[lane]; read && (*page.Total != total || len(page.Items) != total) {
				t.Fatalf("%q single lane %s total %d with %d rows, want %d", c.query, lane, *page.Total, len(page.Items), total)
			}
		}
	}
	// An unknown state fails the whole request, also beside a known one.
	for _, path := range []string{all, one + "done", one + "implement"} {
		for _, query := range []string{"?state=bogus", "?state=queued&state=bogus"} {
			f.st.reset()
			response := f.get(path+query, "")
			if reads := f.st.reset(); response.Code != http.StatusBadRequest || len(reads) != 0 {
				t.Fatalf("%s%s status=%d after reads %v, want 400 and no read", path, query, response.Code, boardLaneTrace(reads))
			}
		}
	}
}

func testBoardLaneFilters(t *testing.T) {
	f := newBoardLaneFixture(t)
	mine, other := f.crate("Mine"), f.crate("Other")
	// Three unfinished and three finished tasks: one matches every filter, one
	// just misses each, and one belongs to no crate.
	for _, half := range []struct {
		prefix string
		lane   string
	}{{"open", "implement"}, {"done", "done"}} {
		yes := boardLaneTask(half.lane, half.prefix+"-yes")
		yes.Repo, yes.Title, yes.PlanState = "ui", "Needle in the board", core.PlanCompleted
		yes.Assignee, yes.Crate = &core.TaskAssignee{UserID: "usr_mine"}, &core.TaskCrate{ID: mine}
		f.add(yes, 60)
		no := boardLaneTask(half.lane, half.prefix+"-no")
		no.Repo, no.Title, no.PlanState = "uix", "Needl in the board", core.PlanNotRequired
		no.Assignee, no.Crate = &core.TaskAssignee{UserID: "usr_mine2"}, &core.TaskCrate{ID: other}
		f.add(no, 61)
		free := boardLaneTask(half.lane, half.prefix+"-free")
		free.Repo, free.PlanState = "api", core.PlanNotRequired
		f.add(free, 90)
		// The attachment times are also the last update of each task.
		for id, at := range map[string]int{half.prefix + "-yes": 30, half.prefix + "-no": 40} {
			suffix := map[bool]string{true: "mine", false: "mine-2"}[strings.HasSuffix(id, "-yes")]
			when := f.now.Add(-time.Duration(at) * time.Minute)
			f.event(core.Event{TaskID: id, Kind: store.TaskContextRequirementAdded, At: when, Payload: core.JSONPayload(map[string]any{"id": "req-" + suffix, "version": 1})})
			f.event(core.Event{TaskID: id, Kind: store.TaskContextDesignAdded, At: when, Payload: core.JSONPayload(map[string]any{"id": "design-" + suffix, "version": 1})})
		}
	}
	at := func(minutes int) string {
		return url.QueryEscape(f.now.Add(-time.Duration(minutes) * time.Minute).Format(time.RFC3339))
	}
	both, yes := []string{"yes", "no", "free"}, []string{"yes"}
	for _, c := range []struct {
		query string
		want  []string
	}{
		{"", both},
		{"repository=ui", yes},
		{"repo=ui", yes},
		{"plan_state=completed", yes},
		{"assignee=usr_mine", yes},
		{"assignee=unassigned", []string{"free"}},
		{"q=NEEDLE", yes},
		{"serves_requirement=req-mine", yes},
		{"governing_design=design-mine", yes},
		{"crate=" + mine, yes},
		{"no_crate=true", []string{"free"}},
		{"no_crate=false", both},
		{"updated_from=" + at(30), yes},
		{"updated_to=" + at(30), []string{"no", "free"}},
		{"created_from=" + at(60), yes},
		{"created_to=" + at(60), []string{"no", "free"}},
		{"repository=ui&q=needle&crate=" + mine, yes},
		{"repository=ui&assignee=usr_mine2", []string{}},
		{"repository=ui&repository=api", []string{"yes", "free"}},
	} {
		query, want := c.query, c.want
		wantOpen, wantDone := []string{}, []string{}
		for _, suffix := range want {
			wantOpen, wantDone = append(wantOpen, "open-"+suffix), append(wantDone, "done-"+suffix)
		}
		lanes := boardLaneAll(t, f.get("/v1/board/lanes?"+query, ""))
		lanes["implement"].want(t, query+" implement", wantOpen, len(wantOpen), 30, 0)
		lanes["done"].want(t, query+" done", wantDone, len(wantDone), 30, 0)
		boardLaneOne(t, f.get("/v1/board/lanes/implement?"+query, "")).want(t, query+" single implement", wantOpen, len(wantOpen), 30, 0)
		boardLaneOne(t, f.get("/v1/board/lanes/done?"+query, "")).want(t, query+" single done", wantDone, len(wantDone), 30, 0)
		// The activity read selects the same tasks for the same filter.
		var rows []json.RawMessage
		if err := json.Unmarshal(f.get("/v1/activity?"+query, "").Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		activity := slices.Sorted(slices.Values(boardLaneAnswer{Items: rows}.ids(t)))
		if board := slices.Sorted(slices.Values(append(slices.Clone(wantOpen), wantDone...))); !slices.Equal(activity, board) {
			t.Fatalf("%q activity = %v, board = %v", query, activity, board)
		}
	}
	for query, message := range map[string]string{
		"plan_state=bogus":       "invalid plan_state",
		"updated_from=yesterday": "updated_from must be an RFC 3339 instant",
		"created_to=1":           "created_to must be an RFC 3339 instant",
		"updated_from=" + at(1) + "&updated_to=" + at(2): "updated_from must precede updated_to",
		"created_from=" + at(1) + "&created_to=" + at(1): "created_from must precede created_to",
		"no_crate=maybe":              "no_crate must be true or false",
		"no_crate=true&no_crate=true": "no_crate must be supplied once",
		"no_crate=true&crate=" + mine: "no_crate cannot be combined with crate",
	} {
		activity := f.get("/v1/activity?"+query, "")
		for _, path := range []string{"/v1/board/lanes?", "/v1/board/lanes/done?", "/v1/board/lanes/implement?"} {
			f.st.reset()
			response := f.get(path+query, "")
			if reads := f.st.reset(); response.Code != http.StatusBadRequest || len(reads) != 0 || !strings.Contains(response.Body.String(), message) || response.Body.String() != activity.Body.String() {
				t.Fatalf("%s%s status=%d body=%q after reads %v, want 400 %q", path, query, response.Code, response.Body, boardLaneTrace(reads), activity.Body)
			}
		}
	}
}

// A parent task is never a card. It leaves the selection inside the store, so
// it neither counts nor takes a place on a page.
func testBoardLaneAnchors(t *testing.T) {
	f := newBoardLaneFixture(t)
	f.add(core.Task{ID: "parent-open", State: core.TaskQueued, NextStage: core.StageImplement}, 1)
	f.add(core.Task{ID: "parent-done", State: core.TaskMerged}, 1)
	child := boardLaneTask("implement", "child-open")
	child.ParentTaskID = "parent-open"
	f.add(child, 10)
	child = boardLaneTask("done", "child-done")
	child.ParentTaskID = "parent-done"
	f.add(child, 10)
	for _, query := range []string{"?limit=1", "?limit=1&state=queued&state=merged"} {
		lanes := boardLaneAll(t, f.get("/v1/board/lanes"+query, ""))
		lanes["implement"].want(t, "implement", []string{"child-open"}, 1, 1, 0)
		lanes["done"].want(t, "done", []string{"child-done"}, 1, 1, 0)
		boardLaneOne(t, f.get("/v1/board/lanes/implement"+query, "")).want(t, "single implement", []string{"child-open"}, 1, 1, 0)
		boardLaneOne(t, f.get("/v1/board/lanes/done"+query, "")).want(t, "single done", []string{"child-done"}, 1, 1, 0)
	}
	// Both parents are stored, so their absence above is the exclusion.
	stored, err := f.base.ListTasksFiltered(f.context("alpha"), store.TaskFilter{Query: "parent-"})
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored parents = %d (%v), want 2", len(stored), err)
	}
}

func testBoardLaneBounds(t *testing.T) {
	f := newBoardLaneFixture(t)
	f.add(boardLaneTask("implement", "bound-1"), 10)
	f.add(boardLaneTask("implement", "bound-2"), 20)
	f.add(boardLaneTask("done", "bound-3"), 30)
	refused := func(path string) {
		t.Helper()
		f.st.reset()
		response := f.get(path, "")
		if reads := f.st.reset(); response.Code != http.StatusBadRequest || len(reads) != 0 || response.Header().Get("X-Conveyor-Total") != "" {
			t.Fatalf("%s status=%d body=%q after reads %v, want 400 before any read", path, response.Code, response.Body, boardLaneTrace(reads))
		}
	}
	accepted := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		f.st.reset()
		response := f.get(path, "")
		if reads := f.st.reset(); response.Code != http.StatusOK || len(reads) == 0 {
			t.Fatalf("%s status=%d body=%q after reads %v, want 200", path, response.Code, response.Body, boardLaneTrace(reads))
		}
		return response
	}
	for _, lane := range boardLaneKeys {
		accepted("/v1/board/lanes/" + lane)
	}
	for _, lane := range []string{"completed", "DONE", "plan", "merged", "done%20"} {
		refused("/v1/board/lanes/" + lane)
	}
	for _, path := range []string{"/v1/board/lanes", "/v1/board/lanes/implement", "/v1/board/lanes/done"} {
		for _, query := range []string{"limit=1", "limit=200"} {
			accepted(path + "?" + query)
		}
		for _, query := range []string{"limit=0", "limit=201", "limit=-1", "limit=", "limit=x", "limit=1&limit=1", "since=", "since=x"} {
			refused(path + "?" + query)
		}
	}
	for _, query := range []string{"offset=0", "offset=", "limit=5&offset=0", "limit=5&offset=1", "limit=5&offset=0&offset=0"} {
		refused("/v1/board/lanes?" + query)
	}
	for lane, total := range map[string]int{"implement": 2, "done": 1} {
		path := "/v1/board/lanes/" + lane + "?"
		for _, query := range []string{"offset=0", "offset=1", "limit=5&offset=-1", "limit=5&offset=2147483648", "limit=5&offset=", "limit=5&offset=x", "limit=5&offset=0&offset=0"} {
			refused(path + query)
		}
		boardLaneOne(t, accepted(path+"limit=5&offset=0")).want(t, lane+" first page", map[string][]string{"implement": {"bound-1", "bound-2"}, "done": {"bound-3"}}[lane], total, 5, 0)
		for _, offset := range []int{total, total + 1, 2147483647} {
			response := accepted(fmt.Sprintf("%slimit=5&offset=%d", path, offset))
			boardLaneOne(t, response).want(t, fmt.Sprintf("%s at offset %d", lane, offset), []string{}, total, 5, offset)
			boardLaneHeaders(t, response, total, 5, offset)
		}
	}
}

func boardLaneHeaders(t *testing.T, response *httptest.ResponseRecorder, total, limit, offset int) {
	t.Helper()
	for header, want := range map[string]int{"X-Conveyor-Total": total, "X-Conveyor-Limit": limit, "X-Conveyor-Offset": offset} {
		if got := response.Header().Get(header); got != strconv.Itoa(want) {
			t.Fatalf("%s = %q, want %d", header, got, want)
		}
	}
}

// walk reads a column page by page until a page is empty, and requires every
// page's total, limit, offset, and headers.
func (f *boardLaneFixture) walk(lane string, limit, total int) []string {
	f.t.Helper()
	var ids []string
	for offset := 0; ; offset += limit {
		response := f.get(fmt.Sprintf("/v1/board/lanes/%s?limit=%d&offset=%d", lane, limit, offset), "")
		page := boardLaneOne(f.t, response)
		got := page.ids(f.t)
		page.want(f.t, fmt.Sprintf("%s offset %d", lane, offset), got, total, limit, offset)
		boardLaneHeaders(f.t, response, total, limit, offset)
		if want := min(limit, max(total-offset, 0)); len(got) != want {
			f.t.Fatalf("%s offset %d holds %d rows, want %d", lane, offset, len(got), want)
		}
		if len(got) == 0 {
			return ids
		}
		if slices.Contains(ids, got[0]) {
			f.t.Fatalf("%s offset %d repeats %s of an earlier page", lane, offset, got[0])
		}
		ids = append(ids, got...)
	}
}

func testBoardLaneOpen(t *testing.T) {
	f := newBoardLaneFixture(t)
	want := f.seed()
	before := f.records()
	for _, lane := range boardLaneOpenKeys {
		for _, limit := range []int{1, 7} {
			if got := f.walk(lane, limit, len(want[lane])); !slices.Equal(got, want[lane]) {
				t.Fatalf("%s by pages of %d = %v, want %v", lane, limit, got, want[lane])
			}
		}
	}
	if after := f.records(); after != before {
		t.Fatal("a lane read changed a stored record")
	}
	// The store's order is not the only thing that orders a column: rows that
	// arrive shuffled still come out newest first and then by ID.
	created := f.now
	row := func(id string, minutes int) activityItem {
		return activityItem{Task: activityTask{ID: id, CreatedAt: created.Add(-time.Duration(minutes) * time.Minute)}}
	}
	page := cutBoardLane([]activityItem{row("c", 2), row("d", 1), row("b", 2), row("a", 3), row("a-tie", 2)}, listPage{Limit: 2, Offset: 1})
	var got []string
	for _, item := range page.Items {
		got = append(got, item.Task.ID)
	}
	if !slices.Equal(got, []string{"a-tie", "b"}) || page.Total != 5 {
		t.Fatalf("shuffled rows give page %v total %d, want [a-tie b] total 5", got, page.Total)
	}
}

func testBoardLaneDone(t *testing.T) {
	f := newBoardLaneFixture(t)
	want := f.seed()["done"]
	before := f.records()
	for _, limit := range []int{1, 50} {
		if got := f.walk("done", limit, len(want)); !slices.Equal(got, want) {
			t.Fatalf("done by pages of %d = %v, want %v", limit, got, want)
		}
	}
	f.st.reset()
	f.get("/v1/board/lanes/done?limit=9&offset=18", "")
	reads := f.st.reset()
	if i := slices.IndexFunc(reads, func(read boardLaneRead) bool { return read.name == "page" }); i < 0 || reads[i].limit != 9 || reads[i].offset != 18 {
		t.Fatalf("the finished page read = %+v, want limit 9 offset 18", reads)
	}
	if after := f.records(); after != before {
		t.Fatal("a lane read changed a stored record")
	}
}

// Only the returned finished rows are projected, however long the history is.
func testBoardLaneCounts(t *testing.T) {
	f := newBoardLaneFixture(t)
	for i := range 300 {
		f.add(boardLaneTask("done", fmt.Sprintf("history-%03d", i)), 100+i)
	}
	f.add(boardLaneTask("implement", "live-1"), 10)
	f.add(boardLaneTask("review", "live-2"), 20)
	open, done := []string{"live-1", "live-2"}, []string{"history-000", "history-001"}
	for path, batches := range map[string][][]string{
		"/v1/board/lanes?limit=2":           {open, done},
		"/v1/board/lanes/done?limit=2":      {done},
		"/v1/board/lanes/implement?limit=2": {open},
	} {
		f.st.reset()
		response := f.get(path, "")
		reads := f.st.reset()
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d", path, response.Code)
		}
		for _, name := range []string{"inputs", "dependents"} {
			if got := boardLaneBatches(reads, name); !reflect.DeepEqual(got, batches) {
				t.Fatalf("%s %s reads = %v, want %v", path, name, got, batches)
			}
		}
		// The projection reuses the orders and markers of its input read.
		if trace := boardLaneTrace(reads); slices.Contains(trace, "orders") || slices.Contains(trace, "markers") || slices.Contains(trace, "unscoped") {
			t.Fatalf("%s reads = %v, want one order and marker selection for each batch", path, trace)
		}
	}
}

func testBoardLaneNames(t *testing.T) {
	f := newBoardLaneFixture(t)
	crates := map[string]string{}
	for i, id := range []string{"open-1", "open-2", "open-3", "done-1", "done-2", "done-3"} {
		task := boardLaneTask(map[bool]string{true: "implement", false: "done"}[i < 3], id)
		crates[id] = f.crate("Crate of " + id)
		task.Crate = &core.TaskCrate{ID: crates[id]}
		f.add(task, 10+i)
	}
	for path, shown := range map[string][]string{
		"/v1/board/lanes?limit=1":                    {"open-1", "done-1"},
		"/v1/board/lanes/implement?limit=1&offset=1": {"open-2"},
		"/v1/board/lanes/done?limit=1&offset=2":      {"done-3"},
	} {
		f.st.reset()
		response := f.get(path, "")
		want := make([]string, len(shown))
		for i, id := range shown {
			want[i] = crates[id]
			if named := fmt.Sprintf(`"crate":{"id":"%s","name":"Crate of %s"}`, crates[id], id); !strings.Contains(response.Body.String(), named) {
				t.Fatalf("%s misses %s: %s", path, named, response.Body)
			}
		}
		slices.Sort(want)
		if got := boardLaneBatches(f.st.reset(), "crates"); !reflect.DeepEqual(got, [][]string{want}) {
			t.Fatalf("%s named crates %v, want only %v in one read", path, got, want)
		}
	}
}

// The rows and tags below are the answers of the activity, reviews, and
// attention reads before their row projection moved into a shared function.
var boardLaneLegacyRows = map[string]string{
	"p-merged":   `{"task":{"id":"p-merged","title":"Title p-merged","repo":"api","state":"merged","next_stage":"review","plan_state":"not_required","context":{},"created_at":"2026-08-18T11:50:05Z"},"last_event_at":"2026-08-18T11:50:05Z","needs_attention":false,"next_action":{"label":"Finished","actor":"none","kind":"terminal","judgment":false,"summary":"This task is finished.","deadline":null,"blocks":[]}}`,
	"p-queued":   `{"task":{"id":"p-queued","title":"Title p-queued","repo":"api","state":"queued","next_stage":"implement","plan_state":"not_required","context":{},"created_at":"2026-08-18T11:40:05Z"},"last_event_at":"2026-08-18T11:40:05Z","needs_attention":false,"next_action":{"label":"Working","actor":"factory","kind":"working","judgment":false,"summary":"An agent is working on this task.","deadline":null,"blocks":[]}}`,
	"p-approval": `{"task":{"id":"p-approval","title":"Title p-approval","repo":"api","state":"awaiting_human","next_stage":"merge","plan_state":"not_required","assignee":{"user_id":"usr_operator","email":"operator@example.test"},"reviewed_head_sha":"abc","context":{},"created_at":"2026-08-18T11:30:05Z"},"latest_stage":"review","last_event_at":"2099-01-01T00:00:00Z","needs_attention":true,"next_action":{"label":"Approve merge","actor":"operator","kind":"merge_approval","judgment":true,"summary":"The reviewed branch is waiting for merge approval.","deadline":null,"blocks":[]}}`,
	"p-parked":   `{"task":{"id":"p-parked","title":"Title p-parked","repo":"api","state":"parked","next_stage":"spec","plan_state":"not_required","assignee":{"user_id":"usr_operator","email":"operator@example.test"},"context":{},"created_at":"2026-08-18T11:20:05Z"},"last_event_at":"2026-08-18T11:20:05Z","needs_attention":true,"next_action":{"label":"Decide on a parked task","actor":"operator","kind":"parked","judgment":true,"summary":"This task is parked.","deadline":null,"blocks":[]}}`,
	"p-running":  `{"task":{"id":"p-running","title":"Title p-running","repo":"api","state":"running","next_stage":"verify","plan_state":"not_required","context":{},"created_at":"2026-08-18T11:10:05Z"},"latest_stage":"implement","last_event_at":"2099-01-01T00:00:00Z","needs_attention":true,"next_action":{"label":"Forge failure","actor":"operator","kind":"forge_failure","judgment":false,"summary":"A forge write failed. There is no review round to retry.","deadline":null,"blocks":[]},"forge_failure":{"category":"auth","detail":"refused","surface":"GitHub issue publication","at":"2026-08-18T11:15:05Z","automatic_retry_exhausted":false}}`,
}

var boardLaneLegacyAnswers = []struct {
	path, tag, cursor, total, limit, offset string
	ids                                     []string
}{
	{"/v1/activity", `"a1.1787054460000000.djI6NDA3MDkwODgwMDAwMDAwMDoxNQ.c0b9311ac724c592cca983fbe796ac078595d4ce7e600604cb77fa3e76cd0126"`, "djI6NDA3MDkwODgwMDAwMDAwMDoxNQ", "5", "100", "0", []string{"p-merged", "p-queued", "p-approval", "p-parked", "p-running"}},
	{"/v1/activity?limit=2&offset=1", `"a1.1787054460000000.djI6NDA3MDkwODgwMDAwMDAwMDoxNA.8cb2bc4fb0c41c976393ddbb78dee61210fe7b0335b431adf0f9da032893354a"`, "djI6NDA3MDkwODgwMDAwMDAwMDoxNA", "5", "2", "1", []string{"p-queued", "p-approval"}},
	{"/v1/activity?since=djI6MTc4NzA1MzIwNTAwMDAwMDo0", `"a1.1787054460000000.djI6NDA3MDkwODgwMDAwMDAwMDoxNQ.c0b9311ac724c592cca983fbe796ac078595d4ce7e600604cb77fa3e76cd0126"`, "djI6NDA3MDkwODgwMDAwMDAwMDoxNQ", "5", "100", "0", []string{"p-merged", "p-approval", "p-running"}},
	{"/v1/reviews", `"05d65697c3be1130154cfbc9eb3b832ebadb80bd54ec436886e3a6c3a054e0c2"`, "djI6NDA3MDkwODgwMDAwMDAwMDoxNQ", "", "", "", []string{"p-approval", "p-running"}},
	{"/v1/attention/tasks", `"abfe0b9f76b89774ea2b016e0e718debc7f3d198dcb4c628a5f19540ea15019c"`, "djI6NDA3MDkwODgwMDAwMDAwMDoxNA", "2", "100", "0", []string{"p-approval", "p-parked"}},
}

// boardLaneLegacy seeds the rows of boardLaneLegacyRows.
func boardLaneLegacy(f *boardLaneFixture) {
	f.t.Helper()
	assignee := &core.TaskAssignee{UserID: intakeOwner(core.WorkspaceRoleOperator), Email: "operator@example.test"}
	f.st.validation = &store.ActivityValidation{EventCount: 40, EventMaxID: 41, Signature: [32]byte{1, 2, 3}, PassedDeadlines: 4}
	f.add(core.Task{ID: "p-merged", State: core.TaskMerged, NextStage: core.StageReview}, 10)
	f.add(core.Task{ID: "p-queued", State: core.TaskQueued, NextStage: core.StageImplement}, 20)
	f.add(core.Task{ID: "p-approval", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, MergeApproval: true, NextStage: core.StageMerge, Assignee: assignee, ReviewedHeadSHA: "abc"}, 30)
	f.add(core.Task{ID: "p-parked", State: core.TaskParked, NextStage: core.StageSpec, Assignee: assignee}, 40)
	f.add(core.Task{ID: "p-running", State: core.TaskRunning, NextStage: core.StageVerify}, 50)
	f.event(core.Event{TaskID: "p-running", Kind: "github_issue.publication_failed", At: f.now.Add(-45 * time.Minute), Payload: core.JSONPayload(map[string]any{"forge_error_category": "auth", "last_error": "refused"})})
	f.ran("p-approval", core.StageReview)
	f.ran("p-running", core.StageImplement)
	// The store stamps a job with the wall clock, so a later event of a fixed
	// time keeps the last event time of the row fixed.
	for _, id := range []string{"p-approval", "p-running"} {
		f.event(core.Event{TaskID: id, Kind: "task.note", At: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)})
	}
}

func testBoardLaneParity(t *testing.T) {
	f := newBoardLaneFixture(t)
	boardLaneLegacy(f)
	for _, c := range boardLaneLegacyAnswers {
		rows := make([]string, len(c.ids))
		for i, id := range c.ids {
			rows[i] = boardLaneLegacyRows[id]
		}
		want := "[" + strings.Join(rows, ",") + "]\n"
		headers := http.Header{"Content-Type": {"application/json"}, "Etag": {c.tag}, "Vary": {"Accept-Encoding"}, "X-Conveyor-Cursor": {c.cursor}}
		for name, value := range map[string]string{"X-Conveyor-Total": c.total, "X-Conveyor-Limit": c.limit, "X-Conveyor-Offset": c.offset} {
			if value != "" {
				headers.Set(name, value)
			}
		}
		plain := f.get(c.path, "")
		if plain.Code != http.StatusOK || plain.Body.String() != want || !reflect.DeepEqual(plain.Header(), headers) {
			t.Fatalf("%s status=%d headers=%v body=%s\nwant headers=%v body=%s", c.path, plain.Code, plain.Header(), plain.Body, headers, want)
		}
		zipped := f.send(c.path, func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") })
		if zipped.Code != http.StatusOK || zipped.Header().Get("Content-Encoding") != "gzip" || zipped.Header().Get("ETag") != c.tag || string(boardLaneGunzip(t, zipped.Body.Bytes())) != want {
			t.Fatalf("%s gzip status=%d headers=%v", c.path, zipped.Code, zipped.Header())
		}
	}

	// A lane row is the activity row, byte for byte.
	lanes := boardLaneAll(t, f.get("/v1/board/lanes", ""))
	seen := 0
	for lane, id := range map[string]string{"done": "p-merged", "implement": "p-queued", "merge": "p-approval", "triage": "p-parked", "verify": "p-running"} {
		single := boardLaneOne(t, f.get("/v1/board/lanes/"+lane, ""))
		for _, page := range []boardLaneAnswer{lanes[lane], single} {
			page.want(t, lane, []string{id}, 1, 30, 0)
			if string(page.Items[0]) != boardLaneLegacyRows[id] {
				t.Fatalf("%s row = %s\nwant %s", lane, page.Items[0], boardLaneLegacyRows[id])
			}
			seen++
		}
	}
	if seen != 2*len(boardLaneLegacyRows) {
		t.Fatalf("compared %d rows", seen)
	}
	// Compression changes the bytes on the wire and nothing else.
	for _, path := range []string{"/v1/board/lanes", "/v1/board/lanes/merge", "/v1/board/lanes/done"} {
		plain := f.get(path, "")
		zipped := f.send(path, func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") })
		if zipped.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(boardLaneGunzip(t, zipped.Body.Bytes()), plain.Body.Bytes()) || zipped.Header().Get("ETag") != plain.Header().Get("ETag") {
			t.Fatalf("%s gzip headers=%v, identity headers=%v", path, zipped.Header(), plain.Header())
		}
		if refused := f.send(path, func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip;q=0") }); refused.Header().Get("Content-Encoding") != "" || !bytes.Equal(refused.Body.Bytes(), plain.Body.Bytes()) {
			t.Fatalf("%s compressed an answer whose request refuses gzip", path)
		}
	}
}

func testBoardLaneAuth(t *testing.T) {
	paths := []string{"/v1/board/lanes", "/v1/board/lanes/implement", "/v1/board/lanes/done"}
	f := newBoardLaneFixture(t)
	f.add(boardLaneTask("implement", "alpha-open"), 10)
	f.add(boardLaneTask("done", "alpha-done"), 20)
	beta := boardLaneTask("implement", "beta-open")
	beta.Workspace = "beta"
	f.add(beta, 5)
	beta = boardLaneTask("done", "beta-done")
	beta.Workspace = "beta"
	f.add(beta, 6)
	f.server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "ses_viewer", OwnerUserID: intakeOwner(core.WorkspaceRoleViewer), Kind: core.CredentialUser, Scope: core.CredentialScopeUser, Method: core.CredentialMethodSession,
	}}
	f.server.Credentials.(staticCredentialVerifier)["retired-agent"] = core.AuthenticatedCredential{ID: "agt", OwnerUserID: intakeOwner(core.WorkspaceRoleOperator), Kind: retiredAgentKind, Scope: core.CredentialScopeUser}
	before := f.records()
	bearer := func(token, workspace string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("X-Workspace-ID", workspace)
		}
	}
	maintainer := humanIntakeToken(core.WorkspaceRoleMaintainer)
	for _, c := range []struct {
		name   string
		change func(*http.Request)
		status int
		rows   string
	}{
		{"viewer token", bearer(humanIntakeToken(core.WorkspaceRoleViewer), "alpha"), http.StatusOK, "alpha"},
		{"viewer session", func(r *http.Request) {
			r.Header.Del("Authorization")
			r.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
		}, http.StatusOK, "alpha"},
		{"operator token", bearer(humanIntakeToken(core.WorkspaceRoleOperator), "alpha"), http.StatusOK, "alpha"},
		{"member of both in alpha", bearer(maintainer, "alpha"), http.StatusOK, "alpha"},
		{"member of both in beta", bearer(maintainer, "beta"), http.StatusOK, "beta"},
		{"foreign owner at home", bearer("pat-foreign", "beta"), http.StatusOK, "beta"},
		{"foreign owner in alpha", bearer("pat-foreign", "alpha"), http.StatusNotFound, ""},
		{"nonmember", bearer("pat-unbound", "alpha"), http.StatusNotFound, ""},
		{"unknown workspace", bearer(maintainer, "gamma"), http.StatusNotFound, ""},
		{"two workspaces in one request", func(r *http.Request) {
			bearer(maintainer, "alpha")(r)
			r.URL.RawQuery = "workspace_id=beta"
		}, http.StatusBadRequest, ""},
		{"no credential", func(r *http.Request) { r.Header.Del("Authorization") }, http.StatusUnauthorized, ""},
		{"unknown token", bearer("nobody", "alpha"), http.StatusUnauthorized, ""},
		{"retired agent credential", bearer("retired-agent", "alpha"), http.StatusUnauthorized, ""},
	} {
		activity := f.send("/v1/activity", c.change)
		for _, path := range paths {
			f.st.reset()
			response := f.send(path, c.change)
			reads := f.st.reset()
			if response.Code != activity.Code || response.Code != c.status || (len(reads) > 0) != (c.status == http.StatusOK) {
				t.Fatalf("%s on %s status=%d after reads %v, activity=%d, want %d", c.name, path, response.Code, boardLaneTrace(reads), activity.Code, c.status)
			}
			if c.status != http.StatusOK {
				if response.Body.String() != activity.Body.String() || response.Header().Get("WWW-Authenticate") != activity.Header().Get("WWW-Authenticate") {
					t.Fatalf("%s on %s refusal = %q %v, activity = %q %v", c.name, path, response.Body, response.Header(), activity.Body, activity.Header())
				}
				continue
			}
			other := map[string]string{"alpha": "beta", "beta": "alpha"}[c.rows]
			if body := response.Body.String(); !strings.Contains(body, `"id":"`+c.rows+"-") || strings.Contains(body, `"id":"`+other+"-") {
				t.Fatalf("%s on %s rows = %s, want only those of %s", c.name, path, body, c.rows)
			}
		}
	}
	if after := f.records(); after != before {
		t.Fatal("a board read changed a stored record")
	}

	// A credential that is valid on its own surface opens no board read.
	t.Run("restricted", func(t *testing.T) {
		const alpha = "?workspace_id=alpha"
		companion := newCompanionHarness(t)
		_, token := companion.create(`{"name":"Lanes","capabilities":["forum_participate","claim_work"],"allowed_stages":["implement"]}`)
		companion.want(http.StatusOK, token, http.MethodGet, "/v1/workspaces/alpha/companions/events", "")
		environment := newFeedbackHarness(t)
		if response := environment.accept(feedbackMinimalSignal); response.Code != http.StatusAccepted {
			t.Fatalf("environment key on its own route = %d", response.Code)
		}
		oauth := newOAuthHarness(t)
		_, pair := oauth.grant()
		if result := oauth.mcp(pair.AccessToken, "list_workspaces", map[string]any{"workspace_id": "alpha"}); result.status != http.StatusOK || result.isError {
			t.Fatalf("OAuth token on the agent connection = %+v", result)
		}
		for _, path := range append([]string{"/v1/activity"}, paths...) {
			path += alpha
			for name, answer := range map[string][2]*httptest.ResponseRecorder{
				"Companion token": {companion.do(token, http.MethodGet, path, ""), companion.do(companion.operator(), http.MethodGet, path, "")},
				"environment key": {environment.do(environment.key.Value, http.MethodGet, path, ""), environment.do(environment.manager(), http.MethodGet, path, "")},
				"OAuth token":     {oauth.do(oauthRequest{method: http.MethodGet, path: path, bearer: pair.AccessToken}), oauth.do(oauthRequest{method: http.MethodGet, path: path, bearer: oauth.memberPAT})},
			} {
				if answer[0].Code != http.StatusUnauthorized || answer[1].Code != http.StatusOK {
					t.Fatalf("%s on %s = %d and a person's token = %d, want 401 and 200", name, path, answer[0].Code, answer[1].Code)
				}
			}
		}
	})
}

// The in-memory store answers the open read with the tasks of every workspace.
// Neither route may project, count, or page a task of another one.
func testBoardLaneWorkspaces(t *testing.T) {
	f := newBoardLaneFixture(t)
	// The two workspaces alternate in time, so a foreign row that got through
	// would take a place on each page. Only beta has a task in review.
	want := map[string][]string{}
	for i := range 6 {
		for j, workspace := range []string{"beta", "alpha"} {
			task := boardLaneTask("implement", fmt.Sprintf("%s-open-%d", workspace, i))
			task.Workspace = workspace
			if workspace == "alpha" || i < 5 {
				f.add(task, 10+2*i+j)
				want[workspace] = append(want[workspace], task.ID)
			}
		}
	}
	review := boardLaneTask("review", "beta-review")
	review.Workspace = "beta"
	f.add(review, 5)
	for _, workspace := range []string{"alpha", "beta"} {
		done := boardLaneTask("done", workspace+"-done")
		done.Workspace = workspace
		f.add(done, 50)
	}
	// The store itself does return the foreign tasks to a request of alpha.
	stored, err := f.st.ListTasksFilteredWithoutBody(f.context("alpha"), store.TaskFilter{Open: true, ExcludeBlueprintAnchors: true})
	foreign := 0
	for _, task := range stored {
		if task.Workspace == "beta" {
			foreign++
		}
	}
	if err != nil || foreign != 6 || len(stored) != 12 {
		t.Fatalf("the open read holds %d tasks, %d of them foreign (%v), want 12 and 6", len(stored), foreign, err)
	}
	get := func(workspace, path string) (*httptest.ResponseRecorder, []boardLaneRead) {
		t.Helper()
		f.st.reset()
		response := f.send(path, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleMaintainer))
			r.Header.Set("X-Workspace-ID", workspace)
		})
		return response, f.st.reset()
	}
	reviews := map[string][]string{"alpha": {}, "beta": {"beta-review"}}
	projected := map[string][]string{}
	for workspace, ids := range want {
		projected[workspace] = slices.Sorted(slices.Values(append(slices.Clone(ids), reviews[workspace]...)))
	}
	t.Run("all", func(t *testing.T) {
		for workspace, ids := range want {
			response, reads := get(workspace, "/v1/board/lanes?limit=2")
			lanes := boardLaneAll(t, response)
			lanes["implement"].want(t, workspace+" implement", ids[:2], len(ids), 2, 0)
			lanes["review"].want(t, workspace+" review", reviews[workspace], len(reviews[workspace]), 2, 0)
			lanes["done"].want(t, workspace+" done", []string{workspace + "-done"}, 1, 2, 0)
			if got := boardLaneBatches(reads, "inputs"); !reflect.DeepEqual(got, [][]string{projected[workspace], {workspace + "-done"}}) {
				t.Fatalf("%s projected %v, want only %v and its finished task", workspace, got, projected[workspace])
			}
		}
	})
	t.Run("single", func(t *testing.T) {
		for workspace, ids := range want {
			var paged []string
			for offset := 0; offset <= len(ids); offset += 2 {
				response, reads := get(workspace, fmt.Sprintf("/v1/board/lanes/implement?limit=2&offset=%d", offset))
				page := boardLaneOne(t, response)
				page.want(t, fmt.Sprintf("%s implement at offset %d", workspace, offset), ids[min(offset, len(ids)):min(offset+2, len(ids))], len(ids), 2, offset)
				boardLaneHeaders(t, response, len(ids), 2, offset)
				paged = append(paged, page.ids(t)...)
				if got := boardLaneBatches(reads, "inputs"); !reflect.DeepEqual(got, [][]string{projected[workspace]}) {
					t.Fatalf("%s projected %v, want only %v", workspace, got, projected[workspace])
				}
			}
			if !slices.Equal(paged, ids) {
				t.Fatalf("%s implement by pages = %v, want %v", workspace, paged, ids)
			}
			response, _ := get(workspace, "/v1/board/lanes/review")
			boardLaneOne(t, response).want(t, workspace+" review", reviews[workspace], len(reviews[workspace]), 30, 0)
		}
	})
}

// An in-memory server without workspaces keeps the old unscoped reads. Its
// request carries a stand-in workspace name that no task has.
func testBoardLaneSingleton(t *testing.T) {
	f := newBoardLaneFixture(t)
	server := NewServer(f.st)
	server.nextActionClock = f.server.nextActionClock
	ctx := store.WithActor(t.Context(), store.SystemActor())
	for i, lane := range []string{"implement", "done", "done", "done"} {
		task := boardLaneTask(lane, fmt.Sprintf("single-%d", i))
		task.CreatedAt = f.now.Add(-time.Duration(i+1) * time.Minute)
		if err := f.base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedMemoryHandler(server)
	get := func(path string) (*httptest.ResponseRecorder, []string) {
		t.Helper()
		f.st.reset()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response, boardLaneTrace(f.st.reset())
	}
	count := func(trace []string, name string) (n int) {
		for _, read := range trace {
			if read == name {
				n++
			}
		}
		return n
	}
	response, trace := get("/v1/board/lanes?limit=2")
	if count(trace, "unscoped") != 1 || count(trace, "open") != 1 || count(trace, "page") != 0 {
		t.Fatalf("all lanes made %d unscoped reads in %v, want one, after one open read", count(trace, "unscoped"), trace)
	}
	lanes := boardLaneAll(t, response)
	lanes["implement"].want(t, "implement", []string{"single-0"}, 1, 2, 0)
	lanes["done"].want(t, "done", []string{"single-1", "single-2"}, 3, 2, 0)
	response, trace = get("/v1/board/lanes/done?limit=2&offset=2")
	if count(trace, "unscoped") != 1 || count(trace, "page") != 0 {
		t.Fatalf("done made %d unscoped reads in %v, want one", count(trace, "unscoped"), trace)
	}
	boardLaneOne(t, response).want(t, "done", []string{"single-3"}, 3, 2, 2)
	// This server lists the tasks of every workspace, and its validation read
	// covers one stand-in workspace. A task write it does not count still
	// gives a fresh answer to the old tag, because the tag digests the body
	// and no tag answers before the read.
	sendTagged := func(path, tag string) (*httptest.ResponseRecorder, []string) {
		t.Helper()
		f.st.reset()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("If-None-Match", tag)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response, boardLaneTrace(f.st.reset())
	}
	for _, c := range []struct {
		path, id, lane string
	}{
		{"/v1/board/lanes?limit=2", "single-new-open", "implement"},
		{"/v1/board/lanes/implement?limit=2", "single-new-lane", "implement"},
		{"/v1/board/lanes/done?limit=2", "single-new-done", "done"},
	} {
		cold, _ := get(c.path)
		tag := boardLaneTagOf(t, cold)
		if again, trace := sendTagged(c.path, tag); again.Code != http.StatusNotModified || count(trace, "unscoped")+count(trace, "open") == 0 {
			t.Fatalf("%s unchanged status=%d reads=%v, want 304 after the read", c.path, again.Code, trace)
		}
		before, err := f.base.ReadActivityValidation(store.WithWorkspace(ctx, "default"), f.now)
		if err != nil {
			t.Fatal(err)
		}
		task := boardLaneTask(c.lane, c.id)
		task.CreatedAt = f.now.Add(-time.Second)
		if err := f.base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if after, err := f.base.ReadActivityValidation(store.WithWorkspace(ctx, "default"), f.now); err != nil || after != before {
			t.Fatalf("the stand-in workspace's validation read counted a task of no workspace: equal=%v (%v)", after == before, err)
		}
		changed, _ := sendTagged(c.path, tag)
		if changed.Code != http.StatusOK || boardLaneTagOf(t, changed) == tag || !strings.Contains(changed.Body.String(), c.id) {
			t.Fatalf("%s after a new task status=%d body=%s, want 200 with the new task and a new tag", c.path, changed.Code, changed.Body)
		}
	}
	lanes = boardLaneAll(t, func() *httptest.ResponseRecorder { r, _ := get("/v1/board/lanes?limit=2"); return r }())
	lanes["implement"].want(t, "implement", []string{"single-new-lane", "single-new-open"}, 3, 2, 0)
	lanes["done"].want(t, "done", []string{"single-new-done", "single-1"}, 4, 2, 0)
	// With workspaces, a failed page read never falls back to that path.
	f.st.reset()
	f.st.failures["page"] = 1
	failed := f.get("/v1/board/lanes/done", "")
	fired := f.st.failed
	if trace := boardLaneTrace(f.st.reset()); failed.Code != http.StatusInternalServerError || fired != 1 || slices.Contains(trace, "unscoped") {
		t.Fatalf("scoped failure status=%d fired=%d reads=%v", failed.Code, fired, trace)
	}
}

var (
	boardLaneTraceAll  = []string{"validation", "open", "inputs", "dependents", "page", "inputs", "dependents", "crates", "validation"}
	boardLaneTraceOpen = []string{"validation", "open", "inputs", "dependents", "crates", "validation"}
	boardLaneTraceDone = []string{"validation", "page", "inputs", "dependents", "crates", "validation"}
)

// A 200 takes one pass: the first validation read, the open selection before
// the finished one, the crate names of the final rows, and the second
// validation read. A 304 reads the validation state alone and no task row.
func testBoardLaneTraces(t *testing.T) {
	f := newBoardLaneFixture(t)
	for i, lane := range append([]string{"done"}, boardLaneOpenKeys...) {
		task := boardLaneTask(lane, "trace-"+lane)
		task.Crate = &core.TaskCrate{ID: f.crate("Trace " + lane)}
		f.add(task, 10+i)
	}
	for path, want := range map[string][]string{
		"/v1/board/lanes":           boardLaneTraceAll,
		"/v1/board/lanes/implement": boardLaneTraceOpen,
		"/v1/board/lanes/done":      boardLaneTraceDone,
	} {
		f.st.reset()
		cold := f.get(path, "")
		if trace := boardLaneTrace(f.st.reset()); cold.Code != http.StatusOK || !slices.Equal(trace, want) {
			t.Fatalf("%s cold status=%d reads=%v, want %v", path, cold.Code, trace, want)
		}
		tag := boardLaneTagOf(t, cold)
		warm := f.get(path, tag)
		if trace := boardLaneTrace(f.st.reset()); warm.Code != http.StatusNotModified || warm.Body.Len() != 0 || warm.Header().Get("ETag") != tag || !slices.Equal(trace, []string{"validation"}) {
			t.Fatalf("%s warm status=%d reads=%v, want 304 after the validation read alone", path, warm.Code, trace)
		}
	}
}

func testBoardLaneScope(t *testing.T) {
	f := newBoardLaneFixture(t)
	const base = "/v1/board/lanes/triage"
	plain, tag := f.stable(base)
	maintainer := func(workspace string) func(*http.Request) {
		return func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleMaintainer))
			r.Header.Set("X-Workspace-ID", workspace)
		}
	}
	// refuse sends another request's tag and requires a whole answer, then
	// requires that the answer's own tag works.
	refuse := func(name, path, foreign string, sameBody bool, change func(*http.Request)) string {
		t.Helper()
		send := func(tag string) *httptest.ResponseRecorder {
			return f.send(path, func(r *http.Request) {
				if change != nil {
					change(r)
				}
				r.Header.Set("If-None-Match", tag)
			})
		}
		response := send(foreign)
		own := response.Header().Get("ETag")
		if response.Code != http.StatusOK || own == foreign || own == "" || (sameBody && response.Body.String() != plain.Body.String()) {
			t.Fatalf("%s: status=%d tag=%q body=%s, want 200 with a tag other than %q", name, response.Code, own, response.Body, foreign)
		}
		if again := send(own); again.Code != http.StatusNotModified {
			t.Fatalf("%s: its own tag gives %d, want 304", name, again.Code)
		}
		return own
	}
	refuse("another lane", "/v1/board/lanes/spec", tag, true, nil)
	refuse("the finished lane", "/v1/board/lanes/done", tag, true, nil)
	refuse("all lanes", "/v1/board/lanes", tag, false, nil)
	refuse("activity", "/v1/activity", tag, false, nil)
	refuse("another limit", base+"?limit=31", tag, false, nil)
	refuse("another offset", base+"?limit=30&offset=1", tag, false, nil)
	for _, query := range []string{"q=x", "repository=ui", "state=queued", "plan_state=needed", "assignee=usr_1", "updated_from=2026-01-01T00:00:00Z", "created_to=2026-01-01T00:00:00Z", "serves_requirement=req-1", "governing_design=design-1", "crate=crate-1", "no_crate=true"} {
		refuse("filter "+query, base+"?"+query, tag, true, nil)
	}
	alpha := refuse("another caller with other grants", base, tag, true, maintainer("alpha"))
	refuse("another workspace", base, alpha, true, maintainer("beta"))
	f.members.setRole(intakeOwner(core.WorkspaceRoleExecutor), "alpha", core.WorkspaceRoleOperator)
	refuse("another caller with the same grants", base, tag, true, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+humanIntakeToken(core.WorkspaceRoleExecutor))
	})
	f.members.setRole(intakeOwner(core.WorkspaceRoleOperator), "alpha", core.WorkspaceRoleViewer)
	refuse("the same caller with fewer grants", base, tag, true, nil)
	f.members.setRole(intakeOwner(core.WorkspaceRoleOperator), "alpha", core.WorkspaceRoleOperator)

	// Every request read one equal validation state, so the scope is the only
	// difference between the tags of equal bodies.
	for i, validation := range f.st.validated {
		if validation != f.st.validated[0] {
			t.Fatalf("validation read %d of %d differs from the first", i, len(f.st.validated))
		}
	}

	for _, path := range []string{base, "/v1/board/lanes/done", "/v1/board/lanes"} {
		_, tag := f.stable(path)
		send := func(fields ...string) *httptest.ResponseRecorder {
			return f.send(path, func(r *http.Request) { r.Header["If-None-Match"] = fields })
		}
		for _, fields := range [][]string{{tag}, {"W/" + tag}, {`"other", ` + tag}, {`"a,b", W/` + tag + `, "c"`}, {`"other"`, tag}} {
			response := send(fields...)
			if response.Code != http.StatusNotModified || response.Body.Len() != 0 || response.Header().Get("ETag") != tag {
				t.Fatalf("%s If-None-Match %q status=%d, want 304", path, fields, response.Code)
			}
		}
		for _, fields := range [][]string{{""}, {`""`}, {`"other"`}, {strings.Trim(tag, `"`)}, {tag[:20]}, {"*"}, {"*, " + tag}, {tag + ", *"}, {tag, "*"}} {
			response := send(fields...)
			if response.Code != http.StatusOK || response.Body.Len() == 0 || response.Header().Get("ETag") != tag {
				t.Fatalf("%s If-None-Match %q status=%d, want 200 with the body", path, fields, response.Code)
			}
		}
		separator := map[bool]string{true: "&", false: "?"}[strings.Contains(path, "?")]
		if response := f.get(path+separator+"since=", tag); response.Code != http.StatusBadRequest {
			t.Fatalf("%s with an empty since status=%d, want 400", path, response.Code)
		}
	}
}

func testBoardLaneChanges(t *testing.T) {
	ptr := func(value string) *string { return &value }
	for _, c := range []struct {
		name string
		// before and after are what the row shows on each side of the change.
		before, after string
		change        func(f *boardLaneFixture, crateID string)
		// uncounted marks a change the validation read does not count, so
		// only the readiness state can carry it into the tag.
		uncounted bool
	}{
		{"task", `"id":"change-approved"`, `"assignee":{"user_id":"usr_new"`, func(f *boardLaneFixture, _ string) {
			if err := store.SetMemoryWorkspaceMember(f.base, "alpha", "usr_new", true); err != nil {
				f.t.Fatal(err)
			}
			if _, err := taskops.New(f.base).SetAssignee(f.context("alpha"), "change-approved", "usr_new"); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		{"order", `"kind":"queued"`, `"actor":"agent","kind":"working"`, func(f *boardLaneFixture, _ string) {
			claim := core.WorkOrderClaim{SessionID: "change-session", ClientToken: "secret", ClaimantID: "worker", Lease: time.Hour}
			if _, err := storetest.For(f.base).ClaimWorkOrder(f.context("alpha"), "change-order", claim); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		{"readiness", "The reviewed branch is waiting for merge approval.", nextaction.MergeApprovalStaleSummary, func(f *boardLaneFixture, _ string) {
			ctx := f.context("alpha")
			task, err := f.base.GetTask(ctx, "change-gate")
			if err != nil {
				f.t.Fatal(err)
			}
			if _, err := f.server.mergeReadiness.read(ctx, task, func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
				return dispatch.MergeReadiness{State: "STALE", HeadSHA: "def"}, nil
			}); err != nil {
				f.t.Fatal(err)
			}
		}, true},
		{"crate", `"name":"Before"`, `"name":"After"`, func(f *boardLaneFixture, crateID string) {
			if _, err := f.st.UpdateCrate(f.context("alpha"), crateID, store.CratePatch{Name: ptr("After")}); err != nil {
				f.t.Fatal(err)
			}
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			paths := []string{"/v1/board/lanes", map[string]string{"task": "/v1/board/lanes/merge", "order": "/v1/board/lanes/implement", "readiness": "/v1/board/lanes/merge", "crate": "/v1/board/lanes/done"}[c.name]}
			f := newBoardLaneFixture(t)
			crateID := f.crate("Before")
			f.add(boardLaneTask("implement", "change-queued"), 10)
			f.order(core.WorkOrder{ID: "change-order", TaskID: "change-queued", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now, QueueDeadline: f.now.Add(time.Hour)})
			f.add(boardLaneTask("merge", "change-approved"), 20)
			f.add(core.Task{ID: "change-gate", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, MergeApproval: true, NextStage: core.StageMerge, ReviewedHeadSHA: "abc"}, 30)
			done := boardLaneTask("done", "change-done")
			done.Crate = &core.TaskCrate{ID: crateID}
			f.add(done, 40)
			tags, bodies := map[string]string{}, map[string]string{}
			for _, path := range paths {
				cold, tag := f.stable(path)
				if tags[path], bodies[path] = tag, cold.Body.String(); !strings.Contains(bodies[path], c.before) {
					t.Fatalf("%s misses %s: %s", path, c.before, bodies[path])
				}
			}
			validation, err := f.base.ReadActivityValidation(f.context("alpha"), f.now)
			if err != nil {
				t.Fatal(err)
			}
			c.change(f, crateID)
			changed, err := f.base.ReadActivityValidation(f.context("alpha"), f.now)
			if err != nil || (changed == validation) != c.uncounted {
				t.Fatalf("the change left the validation read equal=%v (%v), want %v", changed == validation, err, c.uncounted)
			}
			for _, path := range paths {
				response := f.get(path, tags[path])
				if body := response.Body.String(); response.Code != http.StatusOK || body == bodies[path] || !strings.Contains(body, c.after) {
					t.Fatalf("%s after the change status=%d body=%s, want 200 with %s", path, response.Code, body, c.after)
				}
				if boardLaneTagOf(t, response) == tags[path] {
					t.Fatalf("%s kept its tag across the change", path)
				}
				f.stable(path)
			}
		})
	}
	// A covered write to a task outside the page leaves the page as it was.
	// The answer to its old tag is still the whole page, with a new tag.
	t.Run("off page", func(t *testing.T) {
		for path, outside := range map[string]string{
			"/v1/board/lanes?limit=1":           "open-near-2",
			"/v1/board/lanes/implement?limit=1": "open-near-2",
			"/v1/board/lanes/done?limit=1":      "done-near-2",
		} {
			f := newBoardLaneFixture(t)
			for i, id := range []string{"near-1", "near-2"} {
				f.add(boardLaneTask("implement", "open-"+id), 10+i)
				f.add(boardLaneTask("done", "done-"+id), 10+i)
			}
			cold, tag := f.stable(path)
			f.classify(outside)
			response := f.get(path, tag)
			if response.Code != http.StatusOK || response.Body.String() != cold.Body.String() || boardLaneTagOf(t, response) == tag {
				t.Fatalf("%s after a write to %s status=%d same body=%v tag=%q, want 200, the same body, and a tag other than %q", path, outside, response.Code, response.Body.String() == cold.Body.String(), response.Header().Get("ETag"), tag)
			}
			f.stable(path)
		}
	})
}

// A passed deadline changes a next action with no write at all.
func testBoardLaneClock(t *testing.T) {
	for _, path := range []string{"/v1/board/lanes", "/v1/board/lanes/implement"} {
		f := newBoardLaneFixture(t)
		start := f.now
		f.add(boardLaneTask("implement", "clock"), 10)
		f.order(core.WorkOrder{ID: "clock-order", TaskID: "clock", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: start.Add(-time.Hour), QueueDeadline: start.Add(time.Hour), ExecutionStartedAt: start.Add(-time.Hour), ExecutionDeadline: start.Add(20 * time.Second)})
		kind := func(response *httptest.ResponseRecorder) string {
			t.Helper()
			_, rest, found := strings.Cut(response.Body.String(), `"kind":"`)
			if !found {
				t.Fatalf("%s has no next action: %s", path, response.Body)
			}
			value, _, _ := strings.Cut(rest, `"`)
			return value
		}
		cold, tag := f.stable(path)
		f.now = start.Add(15 * time.Second)
		if response := f.get(path, tag); response.Code != http.StatusNotModified {
			t.Fatalf("%s before the deadline status=%d, want 304", path, response.Code)
		}
		f.now = start.Add(25 * time.Second)
		if !f.now.Truncate(time.Minute).Equal(start.Truncate(time.Minute)) {
			t.Fatal("the deadline is not inside one minute")
		}
		passed := f.get(path, tag)
		if passed.Code != http.StatusOK {
			t.Fatalf("%s with the old tag after the deadline status=%d, want 200: the old action %q is stale", path, passed.Code, kind(cold))
		}
		if kind(passed) == kind(cold) {
			t.Fatalf("%s after the deadline still shows %q", path, kind(cold))
		}
		if boardLaneTagOf(t, passed) == tag {
			t.Fatalf("%s kept its tag across the deadline", path)
		}
		f.stable(path)
	}
}

func testBoardLaneMovement(t *testing.T) {
	t.Run("Merge", func(t *testing.T) {
		for _, c := range []struct {
			name string
			// newer finished tasks push the finished copy off its page.
			newer       int
			merge, done []string
			mergeTotal  int
			doneTotal   int
		}{
			// The finished copy is on the page, so the open copy leaves and
			// the next row takes its place.
			{"visible", 0, []string{"move-2", "move-3"}, []string{"move-1", "old"}, 2, 2},
			// The finished copy is off the page, so the server cannot see the
			// pair and the open copy stays until the next refresh.
			{"off page", 2, []string{"move-1", "move-2"}, []string{"new-0", "new-1"}, 3, 4},
		} {
			t.Run(c.name, func(t *testing.T) {
				f := newBoardLaneFixture(t)
				crateID := f.crate("Moving")
				for i, id := range []string{"move-1", "move-2", "move-3"} {
					task := boardLaneTask("merge", id)
					task.Crate = &core.TaskCrate{ID: crateID}
					f.add(task, 10+i)
				}
				f.add(boardLaneTask("done", "old"), 40)
				for i := range c.newer {
					f.add(boardLaneTask("done", fmt.Sprintf("new-%d", i)), 1+i)
				}
				const path = "/v1/board/lanes?limit=2"
				f.stable(path)
				f.st.reset()
				ran := 0
				f.st.after["open"] = func() { ran++; f.command("move-1", core.TaskMergeConfirm) }
				response := f.get(path, "")
				validated := f.st.validated
				trace := boardLaneTrace(f.st.reset())
				if ran != 1 || len(validated) != 2 || validated[0] == validated[1] {
					t.Fatalf("the merge ran %d times and %d validation reads saw it", ran, len(validated))
				}
				lanes := boardLaneAll(t, response)
				lanes["done"].want(t, "done", c.done, c.doneTotal, 2, 0)
				lanes["merge"].want(t, "merge", c.merge, c.mergeTotal, 2, 0)
				boardLaneUntagged(t, response)
				if !slices.Equal(trace, boardLaneTraceAll) {
					t.Fatalf("reads = %v, want exactly one pass", trace)
				}
				settled, _ := f.stable(path)
				lanes = boardLaneAll(t, settled)
				lanes["merge"].want(t, "settled merge", []string{"move-2", "move-3"}, 2, 2, 0)
				lanes["done"].want(t, "settled done", c.done, 2+c.newer, 2, 0)
			})
		}
	})
	// No command reopens a closed task. The fixture leaves the task out of the
	// finished selection, as a reopening between the two selections would: it
	// was closed for the first one and is open for the second.
	t.Run("Reopen", func(t *testing.T) {
		f := newBoardLaneFixture(t)
		f.add(boardLaneTask("implement", "steady"), 10)
		f.add(core.Task{ID: "reopened", State: core.TaskClosed}, 20)
		const path = "/v1/board/lanes"
		f.stable(path)
		f.st.reset()
		f.st.after["open"] = func() { f.st.hidden = "reopened"; f.classify("reopened") }
		response := f.get(path, "")
		if f.st.hidden != "reopened" {
			t.Fatal("the reopening did not run")
		}
		boardLaneUntagged(t, response)
		lanes := boardLaneAll(t, response)
		lanes["implement"].want(t, "implement", []string{"steady"}, 1, 30, 0)
		lanes["done"].want(t, "done", []string{}, 0, 30, 0)
		f.st.hidden = ""
		settled, _ := f.stable(path)
		boardLaneAll(t, settled)["done"].want(t, "settled done", []string{"reopened"}, 1, 30, 0)
	})
	t.Run("Unrelated", func(t *testing.T) {
		for _, path := range []string{"/v1/board/lanes?repository=api", "/v1/board/lanes/implement?repository=api", "/v1/board/lanes/done?repository=api"} {
			f := newBoardLaneFixture(t)
			f.add(boardLaneTask("implement", "shown-open"), 10)
			f.add(boardLaneTask("done", "shown-done"), 20)
			elsewhere := boardLaneTask("implement", "elsewhere")
			elsewhere.Repo = "ui"
			f.add(elsewhere, 5)
			cold, _ := f.stable(path)
			f.st.reset()
			ran := 0
			f.st.after["inputs"] = func() { ran++; f.classify("elsewhere") }
			response := f.get(path, "")
			validated := f.st.validated
			if ran != 1 || len(validated) != 2 || validated[0] == validated[1] {
				t.Fatalf("%s: the write ran %d times and %d validation reads saw it", path, ran, len(validated))
			}
			if response.Code == http.StatusOK && response.Body.String() != cold.Body.String() {
				t.Fatalf("%s body changed: %s, want %s", path, response.Body, cold.Body)
			}
			boardLaneUntagged(t, response)
			if settled, _ := f.stable(path); settled.Body.String() != cold.Body.String() {
				t.Fatalf("%s settled body = %s", path, settled.Body)
			}
		}
	})
}

// A failed read fails the whole answer, also for a request whose tag matches.
func testBoardLaneFailures(t *testing.T) {
	for path, trace := range map[string][]string{
		"/v1/board/lanes":           boardLaneTraceAll,
		"/v1/board/lanes/implement": boardLaneTraceOpen,
		"/v1/board/lanes/done":      boardLaneTraceDone,
	} {
		f := newBoardLaneFixture(t)
		crateID := f.crate("Failing")
		for _, lane := range []string{"implement", "done"} {
			task := boardLaneTask(lane, "fail-"+lane)
			task.Crate = &core.TaskCrate{ID: crateID}
			f.add(task, 10)
		}
		_, tag := f.stable(path)
		check := func(name string, fired int, response *httptest.ResponseRecorder) {
			t.Helper()
			if fired != 1 || response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" {
				t.Fatalf("%s with failed %s (fired %d) status=%d body=%q, want a generic 500", path, name, fired, response.Code, response.Body)
			}
			for _, header := range []string{"Etag", "X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset", "Content-Encoding"} {
				if value, present := response.Header()[header]; present {
					t.Fatalf("%s with failed %s carries %s %q", path, name, header, value)
				}
			}
		}
		// A matching tag reads the validation state alone, so its failure is
		// the one that request can meet.
		f.st.reset()
		f.st.failures["validation"] = 1
		tagged := f.get(path, tag)
		fired := f.st.failed
		if reads := boardLaneTrace(f.st.reset()); !slices.Equal(reads, []string{"validation"}) {
			t.Fatalf("%s with a matching tag read %v", path, reads)
		}
		check("validation read with a matching tag", fired, tagged)
		// Each read of the pass fails once, by its place in the pass.
		calls := map[string]int{}
		for i, name := range trace {
			calls[name]++
			f.st.reset()
			f.st.failures[name] = calls[name]
			response := f.get(path, "")
			fired := f.st.failed
			reads := boardLaneTrace(f.st.reset())
			check(fmt.Sprintf("%s read %d", name, calls[name]), fired, response)
			if !slices.Equal(reads, trace[:i+1]) {
				t.Fatalf("%s kept reading after failed %s: %v", path, name, reads)
			}
		}
		f.members.inner.authorizeErrs = map[core.Capability]error{core.CapabilityConfirmDocuments: errBoardLane}
		asked := len(f.members.inner.capabilityCalls)
		response := f.get(path, tag)
		fired = 0
		for _, capability := range f.members.inner.capabilityCalls[asked:] {
			if capability == core.CapabilityConfirmDocuments {
				fired++
			}
		}
		check("caller options", fired, response)
		f.members.inner.authorizeErrs = nil
		if response := f.get(path, tag); response.Code != http.StatusNotModified {
			t.Fatalf("%s after the failures status=%d, want 304", path, response.Code)
		}
	}
}

// The trusted authors of the configuration change a row with no table
// write, so a configuration change ends every tag.
func testBoardLaneConfiguration(t *testing.T) {
	f := newBoardLaneFixture(t)
	f.add(boardLaneTask("implement", "configured"), 10)
	trusted := []string{"usr_before"}
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Repos: []config.Repo{{Name: "api", TrustedAuthors: slices.Clone(trusted)}}}, nil
	}
	for _, path := range []string{"/v1/board/lanes", "/v1/board/lanes/implement", "/v1/board/lanes/done"} {
		trusted = []string{"usr_before"}
		cold, tag := f.stable(path)
		trusted = []string{"usr_after"}
		response := f.get(path, tag)
		if response.Code != http.StatusOK || response.Body.String() != cold.Body.String() || boardLaneTagOf(t, response) == tag {
			t.Fatalf("%s after a configuration change status=%d, want 200 with the same body and a new tag", path, response.Code)
		}
		f.stable(path)
	}
	f.server.ConfigProvider = func(context.Context) (*config.Config, error) { return nil, errBoardLane }
	if response := f.get("/v1/board/lanes", ""); response.Code != http.StatusInternalServerError {
		t.Fatalf("a failed configuration read status=%d, want 500", response.Code)
	}
}

// An unfiltered board read works out the workspace attention count from the
// open rows it projected, and the badge then reads that count without a count
// of its own. The count equals the store's own count. A filtered read, a read
// of the finished lane alone, and a read that a notice crossed store nothing.
func testBoardLaneAttention(t *testing.T) {
	f := newBoardLaneFixture(t)
	f.seed()
	for i, task := range []core.Task{
		{ID: "gate-merge", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, MergeApproval: true, NextStage: core.StageMerge, ReviewedHeadSHA: "abc"},
		{ID: "gate-plan", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, NextStage: core.StageImplement},
		{ID: "gate-parked", State: core.TaskParked, NextStage: core.StageImplement},
	} {
		f.add(task, 5+i)
	}
	want, err := f.base.CountOperatorAttention(f.context("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	if want == 0 {
		t.Fatal("the fixture holds no task that waits for a person's decision")
	}
	cached := func() (int, bool) {
		f.server.attention.drain()
		return f.server.attention.get("alpha")
	}
	clear := func() {
		f.server.attention.mu.Lock()
		f.server.attention.entries = nil
		f.server.attention.mu.Unlock()
	}
	for _, c := range []struct {
		path  string
		seeds bool
	}{
		{"/v1/board/lanes", true},
		{"/v1/board/lanes?limit=1", true},
		{"/v1/board/lanes/implement", true},
		{"/v1/board/lanes/done", false},
		{"/v1/board/lanes?repository=api", false},
		{"/v1/board/lanes?state=queued", false},
		{"/v1/board/lanes?q=gate", false},
	} {
		clear()
		if response := f.get(c.path, ""); response.Code != http.StatusOK {
			t.Fatalf("%s status=%d", c.path, response.Code)
		}
		count, ok := cached()
		if ok != c.seeds || (ok && count != want) {
			t.Fatalf("%s stored count %d (stored=%v), want stored=%v with %d", c.path, count, ok, c.seeds, want)
		}
	}
	clear()
	f.get("/v1/board/lanes", "")
	f.st.reset()
	pending := f.get("/v1/pending-proposals", "")
	var body pendingProposalsResponse
	if pending.Code != http.StatusOK || json.Unmarshal(pending.Body.Bytes(), &body) != nil {
		t.Fatalf("pending proposals status=%d body=%s", pending.Code, pending.Body)
	}
	if reads := boardLaneTrace(f.st.reset()); slices.Contains(reads, "attention") || body.Attention.TaskCount != want {
		t.Fatalf("pending proposals read %v and counted %d tasks, want the stored %d and no count", reads, body.Attention.TaskCount, want)
	}

	// A change notice that lands while the board reads keeps its count out
	// of the cache: it may have been read before the change.
	clear()
	f.st.after["open"] = func() {
		f.server.Changes.Publish(changes.Notice{Workspace: "alpha", Kind: changes.Task, TaskID: "gate-merge"})
	}
	f.get("/v1/board/lanes", "")
	if count, ok := cached(); ok {
		t.Fatalf("a board read crossed by a notice stored count %d", count)
	}
}
