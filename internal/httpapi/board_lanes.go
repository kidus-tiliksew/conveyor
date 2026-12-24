package httpapi

import (
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The Board reads its columns through two routes: one request returns the
// first page of every column, and one returns a later page of a single column.
// Open work and finished work are separate selections, so a long history never
// pushes open work off a page.

// defaultBoardLaneLimit is the default page of each Board column.
const defaultBoardLaneLimit = 30

// boardOpenLanes are the columns that hold unfinished tasks.
var boardOpenLanes = []store.BoardColumn{
	store.ColumnTriage, store.ColumnPlan, store.ColumnImplement, store.ColumnVerify, store.ColumnReview, store.ColumnMerge,
}

// boardLanePage is one page of one Board column. Total counts every matching
// task of the column, not only the returned ones.
type boardLanePage struct {
	Items  []activityItem `json:"items"`
	Total  int            `json:"total"`
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
}

type boardLanesResponse struct {
	Lanes map[store.BoardColumn]boardLanePage `json:"lanes"`
}

// boardLaneRequest is one parsed request and the state its rows and its tag
// are read under.
type boardLaneRequest struct {
	filter     store.TaskFilter
	page       listPage
	opts       store.NextActionOptions
	scope      []byte
	validation store.ActivityValidation
}

// listBoardLanes answers the first page of all seven columns.
func (s *Server) listBoardLanes(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	// Seven columns share one request, so no single offset has a meaning here.
	if _, present := values["offset"]; present {
		http.Error(w, "offset is not supported here: read one lane to page it", http.StatusBadRequest)
		return
	}
	request, ok := s.beginBoardLaneRead(w, r, values, "/v1/board/lanes", "")
	if !ok {
		return
	}
	// The open selection runs before the finished one. A task that finishes
	// between the two is then in both, never in neither.
	open, err := s.readBoardOpenLanes(r.Context(), request)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	done, err := s.readBoardDoneLane(r.Context(), request)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// The finished copy of a task is the newer one, so the open copy leaves its
	// column before the column is counted, sorted, and cut.
	finished := make(map[string]bool, len(done.Items))
	for _, item := range done.Items {
		finished[item.Task.ID] = true
	}
	body := boardLanesResponse{Lanes: map[store.BoardColumn]boardLanePage{store.ColumnCompleted: done}}
	for _, lane := range boardOpenLanes {
		rows := slices.DeleteFunc(open[lane], func(item activityItem) bool { return finished[item.Task.ID] })
		body.Lanes[lane] = cutBoardLane(rows, request.page)
	}
	s.finishBoardLaneRead(w, r, request, body, func() {})
}

// getBoardLane answers one page of one column.
func (s *Server) getBoardLane(w http.ResponseWriter, r *http.Request) {
	lane := store.BoardColumn(chi.URLParam(r, "lane"))
	if lane != store.ColumnCompleted && !slices.Contains(boardOpenLanes, lane) {
		http.Error(w, "lane must be triage, spec, implement, verify, review, merge, or done", http.StatusBadRequest)
		return
	}
	request, ok := s.beginBoardLaneRead(w, r, r.URL.Query(), "/v1/board/lanes/{lane}", lane)
	if !ok {
		return
	}
	var body boardLanePage
	if lane == store.ColumnCompleted {
		done, err := s.readBoardDoneLane(r.Context(), request)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		body = done
	} else {
		open, err := s.readBoardOpenLanes(r.Context(), request)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		body = cutBoardLane(open[lane], request.page)
	}
	s.finishBoardLaneRead(w, r, request, body, func() { request.page.writeHeaders(w, body.Total) })
}

// beginBoardLaneRead parses the shared filter and page parameters, then takes
// the instant, the caller's options, and the first validation read. It answers
// a refused parameter with 400 before any data read. ok is false after it has
// answered.
func (s *Server) beginBoardLaneRead(w http.ResponseWriter, r *http.Request, values url.Values, route string, lane store.BoardColumn) (request boardLaneRequest, ok bool) {
	// These reads have no delta form, and an ignored cursor would look like one.
	if _, present := values["since"]; present {
		http.Error(w, "since is not supported by the board lane reads", http.StatusBadRequest)
		return request, false
	}
	filter, err := parseTaskFilter(values)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return request, false
	}
	page, err := parseListPage(values, defaultBoardLaneLimit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return request, false
	}
	// A parent task records intent and is never work, so no column shows it.
	filter.ExcludeBlueprintAnchors = true
	now := activityClock().UTC().Truncate(time.Microsecond)
	opts, err := s.nextActionOptions(r)
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	opts.Now = now
	query := store.TaskOperationsQuery{TaskFilter: filter, Limit: page.Limit, Offset: page.Offset}
	scope, err := json.Marshal(struct {
		Version string            `json:"version"`
		Route   string            `json:"route"`
		Lane    store.BoardColumn `json:"lane"`
		Read    json.RawMessage   `json:"read"`
	}{"board-lanes-v1", route, lane, activityValidatorScope(r.Context(), query, opts.Capabilities)})
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	validation, err := s.Store.ReadActivityValidation(r.Context(), now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	return boardLaneRequest{filter: filter, page: page, opts: opts, scope: scope, validation: validation}, true
}

// boardLaneStates returns the requested states that are finished, or the ones
// that are not. read is false when the request names only states of the other
// kind, so the selection has no row to read.
func boardLaneStates(requested []core.TaskState, terminal bool) (states []core.TaskState, read bool) {
	for _, state := range requested {
		if core.TaskTerminal(state) == terminal {
			states = append(states, state)
		}
	}
	return states, len(requested) == 0 || len(states) > 0
}

// readBoardOpenLanes reads every matching unfinished task once and returns its
// rows by column. A column is known only after the next action is projected, so
// no smaller read can answer one column.
func (s *Server) readBoardOpenLanes(ctx context.Context, request boardLaneRequest) (map[store.BoardColumn][]activityItem, error) {
	lanes := map[store.BoardColumn][]activityItem{}
	filter := request.filter
	states, read := boardLaneStates(filter.States, false)
	if !read {
		return lanes, nil
	}
	filter.States, filter.Open = states, true
	tasks, err := s.Store.ListTasksFilteredWithoutBody(ctx, filter)
	if err != nil {
		return nil, err
	}
	// The in-memory store lists the open tasks of every workspace. Only those
	// of the request's workspace may be projected, counted, or paged.
	if workspace, bound := store.WorkspaceFromContext(ctx); bound && !s.readsUnscopedTasks() {
		tasks = slices.DeleteFunc(tasks, func(task core.Task) bool { return task.Workspace != workspace })
	}
	rows, err := s.boardLaneRows(ctx, tasks, request.opts)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		lane, err := store.BoardColumnFor(row.Task.State, row.Task.NextStage, row.NextAction.Kind, func() (core.Stage, error) { return row.LatestStage, nil })
		if err != nil {
			return nil, err
		}
		lanes[lane] = append(lanes[lane], row)
	}
	return lanes, nil
}

// readBoardDoneLane reads one page of the matching finished tasks. The store
// counts and cuts them, so only the returned rows are projected.
func (s *Server) readBoardDoneLane(ctx context.Context, request boardLaneRequest) (boardLanePage, error) {
	page := boardLanePage{Items: []activityItem{}, Limit: request.page.Limit, Offset: request.page.Offset}
	filter := request.filter
	states, read := boardLaneStates(filter.States, true)
	if !read {
		return page, nil
	}
	if len(states) == 0 {
		states = []core.TaskState{core.TaskMerged, core.TaskClosed}
	}
	filter.States = states
	listed, err := s.readTaskPage(ctx, store.TaskOperationsQuery{TaskFilter: filter, Limit: page.Limit, Offset: page.Offset})
	if err != nil {
		return boardLanePage{}, err
	}
	rows, err := s.boardLaneRows(ctx, listed.Tasks, request.opts)
	if err != nil {
		return boardLanePage{}, err
	}
	page.Items, page.Total = append(page.Items, rows...), listed.Total
	return page, nil
}

// boardLaneRows projects tasks into the rows the activity read returns. An
// empty selection reads nothing more.
func (s *Server) boardLaneRows(ctx context.Context, tasks []core.Task, opts store.NextActionOptions) ([]activityItem, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	_, rows, _, err := s.boardActivityRows(ctx, tasks, false, activityCursor{}, opts)
	return rows, err
}

// cutBoardLane orders a column's rows as every task list does, newest first
// and then by ID, and returns the requested page with the column's full count.
func cutBoardLane(rows []activityItem, page listPage) boardLanePage {
	slices.SortFunc(rows, func(a, b activityItem) int {
		return cmp.Or(b.Task.CreatedAt.Compare(a.Task.CreatedAt), strings.Compare(a.Task.ID, b.Task.ID))
	})
	start := min(page.Offset, len(rows))
	size := min(page.Limit, len(rows)-start)
	return boardLanePage{Items: append([]activityItem{}, rows[start:start+size]...), Total: len(rows), Limit: page.Limit, Offset: page.Offset}
}

// finishBoardLaneRead names the crates of the rows that are left after the cut,
// encodes the body, and answers it. The second validation read decides whether the body can carry a tag: a write that
// landed during the read can be half in the body, so that body is answered
// once with no ETag, and the write's own change event makes the Board read
// again. pageHeaders runs only when no read has failed.
func (s *Server) finishBoardLaneRead(w http.ResponseWriter, r *http.Request, request boardLaneRequest, body any, pageHeaders func()) {
	if err := s.nameTaskCrates(r.Context(), &body); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	encoded = append(encoded, '\n')
	after, err := s.Store.ReadActivityValidation(r.Context(), request.opts.Now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	pageHeaders()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Vary", "Accept-Encoding")
	if after == request.validation {
		tag := boardLaneTag(request.scope, request.validation, encoded)
		w.Header().Set("ETag", tag)
		if boardLaneUnchanged(r.Header.Values("If-None-Match"), tag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if !acceptsGzip(r.Header.Values("Accept-Encoding")) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(http.StatusOK)
	zw := gzip.NewWriter(w)
	_, _ = zw.Write(encoded)
	_ = zw.Close()
}

// boardLaneTag digests the request's scope, the validation read that preceded
// the rows, and the encoded body. The validation read makes a covered change
// outside the page give a new tag, and the body covers what the validation
// read does not count, such as a crate's name or merge readiness. Each part
// carries its length, so no two requests share one digest input.
func boardLaneTag(scope []byte, validation store.ActivityValidation, body []byte) string {
	state := slices.Clone(validation.Signature[:])
	for _, count := range []int64{validation.EventCount, validation.EventMaxID, validation.PassedDeadlines} {
		state = binary.BigEndian.AppendUint64(state, uint64(count))
	}
	hash := sha256.New()
	for _, part := range [][]byte{scope, state, body} {
		hash.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		hash.Write(part)
	}
	return fmt.Sprintf(`"%x"`, hash.Sum(nil))
}

// boardLaneUnchanged reports whether If-None-Match names tag, alone, weak, or
// in a list. A `*` names no state the caller holds, so a request that carries
// one always gets the body.
func boardLaneUnchanged(fields []string, tag string) bool {
	for _, field := range fields {
		if slices.Contains(splitEntityTags(field), "*") {
			return false
		}
	}
	return ifNoneMatchAdmits(fields, tag)
}
