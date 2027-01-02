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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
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
// are read under. ctx carries the request's loaded configuration and the
// horizon that bounds its tag.
type boardLaneRequest struct {
	ctx        context.Context
	filter     store.TaskFilter
	page       listPage
	opts       store.NextActionOptions
	scope      []byte
	validation store.ActivityValidation
	// readiness names the merge-readiness state of the workspace before the
	// rows are read: the rows peek readiness values that no table holds.
	readiness string
	horizon   *readMemoHorizon
	// unscoped marks the compatibility server that lists the tasks of every
	// workspace while its validation read covers one stand-in workspace.
	// Its tag digests the body too, and no tag of it answers before the read.
	unscoped bool
	// body is the encoded answer an unscoped tag digests.
	body []byte
	// attention receives the workspace attention count when the open
	// selection read every open task of the workspace.
	attention *boardAttentionSeed
}

// boardAttentionSeed is the workspace attention count an unfiltered open
// selection worked out, with the attention cache state it was read under.
type boardAttentionSeed struct {
	counted    bool
	count      int
	started    time.Time
	generation uint64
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
	open, err := s.readBoardOpenLanes(request.ctx, request)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	done, err := s.readBoardDoneLane(request.ctx, request)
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
		done, err := s.readBoardDoneLane(request.ctx, request)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		body = done
	} else {
		open, err := s.readBoardOpenLanes(request.ctx, request)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		body = cutBoardLane(open[lane], request.page)
	}
	s.finishBoardLaneRead(w, r, request, body, func() { request.page.writeHeaders(w, body.Total) })
}

// beginBoardLaneRead parses the shared filter and page parameters, then takes
// the instant, the caller's options and configuration, the readiness state,
// and the first validation read. It answers a refused parameter with 400
// before any data read, and an unchanged board with 304 before any task read.
// ok is false after it has answered.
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
	// Only a request that names no filter member selects every open task, so
	// only its open rows can state the workspace attention count.
	unfiltered := reflect.ValueOf(filter).IsZero()
	// A parent task records intent and is never work, so no column shows it.
	filter.ExcludeBlueprintAnchors = true
	now := activityClock().UTC().Truncate(time.Microsecond)
	// The configuration is loaded once, so the rows and the tag read the same
	// trusted authors.
	ctx, cfg, err := s.requestConfiguration(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	opts, err := s.nextActionOptionsFor(ctx)
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	opts.Now = now
	configuration, err := json.Marshal(cfg)
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	configurationDigest := sha256.Sum256(configuration)
	query := store.TaskOperationsQuery{TaskFilter: filter, Limit: page.Limit, Offset: page.Offset}
	scope, err := json.Marshal(struct {
		Version       string            `json:"version"`
		Route         string            `json:"route"`
		Lane          store.BoardColumn `json:"lane"`
		Read          json.RawMessage   `json:"read"`
		Configuration string            `json:"configuration"`
	}{"board-lanes-v2", route, lane, activityValidatorScope(ctx, query, opts.Capabilities), fmt.Sprintf("%x", configurationDigest)})
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	readiness := s.mergeReadiness.generation(workspace)
	validation, err := s.Store.ReadActivityValidation(ctx, now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return request, false
	}
	horizon := &readMemoHorizon{now: now, until: now.Truncate(time.Minute).Add(time.Minute)}
	request = boardLaneRequest{
		ctx: context.WithValue(ctx, readMemoHorizonKey{}, horizon), filter: filter, page: page, opts: opts,
		scope: scope, validation: validation, readiness: readiness, horizon: horizon,
		unscoped: s.readsUnscopedTasks(),
	}
	if unfiltered && s.attention != nil && !request.unscoped {
		request.attention = &boardAttentionSeed{}
	}
	// Every input of the body is named by the tag: the tables through the
	// validation read, the readiness values through their state, the clock
	// through the tag's expiry, and the caller and configuration through the
	// scope. A tag that matches them now certifies the body without reading it.
	// The unscoped server's validation read misses the rows of other
	// workspaces, so its tags never answer here.
	if tag, admitted := request.admits(r.Header.Values("If-None-Match")); admitted {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("ETag", tag)
		w.WriteHeader(http.StatusNotModified)
		return request, false
	}
	return request, true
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
	workspace, bound := store.WorkspaceFromContext(ctx)
	if request.attention != nil {
		request.attention.started, request.attention.generation = s.attention.begin(workspace)
	}
	tasks, err := s.Store.ListTasksFilteredWithoutBody(ctx, filter)
	if err != nil {
		return nil, err
	}
	// The in-memory store lists the open tasks of every workspace. Only those
	// of the request's workspace may be projected, counted, or paged.
	if bound && !s.readsUnscopedTasks() {
		tasks = slices.DeleteFunc(tasks, func(task core.Task) bool { return task.Workspace != workspace })
	}
	rows, err := s.boardLaneRows(ctx, tasks, request.opts)
	if err != nil {
		return nil, err
	}
	if request.attention != nil {
		// The open rows are every open task of the workspace but the parent
		// tasks, the set the attention count projects, so the count is the
		// rows the Inbox lists among its decisions.
		request.attention.counted, request.attention.count = true, 0
		for _, row := range rows {
			if row.NextAction != nil && store.TaskIsInboxDecision(nextaction.NextAction{Actor: row.NextAction.Actor, Judgment: row.NextAction.Judgment}) {
				request.attention.count++
			}
		}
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
// empty selection reads nothing more. Every instant after which a projection
// can state something else ends the tag: the review lease horizon and each
// row's deadline, including rows that fall outside the page, because they
// still decide a column's membership and total.
func (s *Server) boardLaneRows(ctx context.Context, tasks []core.Task, opts store.NextActionOptions) ([]activityItem, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	_, rows, inputs, err := s.boardActivityRows(ctx, tasks, false, activityCursor{}, opts)
	if err != nil {
		return nil, err
	}
	memoHorizon(ctx, inputs.ValidUntil)
	for _, row := range rows {
		if row.NextAction != nil && row.NextAction.Deadline != nil {
			memoHorizon(ctx, *row.NextAction.Deadline)
		}
	}
	return rows, nil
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
// encodes the body, and answers it. The second validation read and the second
// readiness state decide whether the body can carry a tag: a write that
// landed during the read can be half in the body, so that body is answered
// once with no ETag, and the write's own change event makes the Board read
// again. pageHeaders runs only when no read has failed.
func (s *Server) finishBoardLaneRead(w http.ResponseWriter, r *http.Request, request boardLaneRequest, body any, pageHeaders func()) {
	if err := s.nameTaskCrates(request.ctx, &body); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	encoded = append(encoded, '\n')
	workspace, _ := store.WorkspaceFromContext(request.ctx)
	readiness := s.mergeReadiness.generation(workspace)
	after, err := s.Store.ReadActivityValidation(request.ctx, request.opts.Now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	pageHeaders()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Vary", "Accept-Encoding")
	if after == request.validation && readiness == request.readiness {
		if seed := request.attention; seed != nil && seed.counted {
			s.attention.seed(workspace, seed.count, seed.started, seed.generation)
		}
		if request.unscoped {
			request.body = encoded
		}
		tag := request.tag(request.horizon.until)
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

// boardLaneTagVersion names the board lane tag form:
// "b2.<valid_until micros>.<hex>".
const boardLaneTagVersion = "b2"

// validator digests the request's scope, its validation read, its readiness
// state, its UTC minute, and the tag's expiry, and on the unscoped server the
// encoded body. Each part carries its length, so no two requests share one
// digest input.
func (request boardLaneRequest) validator(validUntil time.Time) string {
	state := slices.Clone(request.validation.Signature[:])
	for _, count := range []int64{request.validation.EventCount, request.validation.EventMaxID, request.validation.PassedDeadlines, request.opts.Now.Truncate(time.Minute).Unix(), validUntil.UnixMicro()} {
		state = binary.BigEndian.AppendUint64(state, uint64(count))
	}
	hash := sha256.New()
	parts := [][]byte{request.scope, state, []byte(request.readiness)}
	if request.unscoped {
		parts = append(parts, request.body)
	}
	for _, part := range parts {
		hash.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		hash.Write(part)
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

// tag is the request's ETag for a body whose inputs hold until validUntil.
func (request boardLaneRequest) tag(validUntil time.Time) string {
	return `"` + boardLaneTagVersion + "." + strconv.FormatInt(validUntil.UnixMicro(), 10) + "." + request.validator(validUntil) + `"`
}

// admits returns the tag that If-None-Match names when that tag still
// certifies the body: the request is before its expiry and the validator
// recomputed from the request's own state matches. A `*` names no state the
// caller holds, so a request that carries one always gets the body.
func (request boardLaneRequest) admits(fields []string) (string, bool) {
	if request.unscoped {
		return "", false
	}
	var candidates []string
	for _, field := range fields {
		members := splitEntityTags(field)
		if slices.Contains(members, "*") {
			return "", false
		}
		candidates = append(candidates, members...)
	}
	for _, candidate := range candidates {
		inner, ok := strings.CutPrefix(strings.TrimPrefix(candidate, "W/"), `"`)
		if !ok {
			continue
		}
		if inner, ok = strings.CutSuffix(inner, `"`); !ok {
			continue
		}
		fields := strings.Split(inner, ".")
		if len(fields) != 3 || fields[0] != boardLaneTagVersion {
			continue
		}
		micros, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || micros <= 0 {
			continue
		}
		validUntil := time.UnixMicro(micros).UTC()
		if request.opts.Now.Before(validUntil) && request.validator(validUntil) == fields[2] {
			return request.tag(validUntil), true
		}
	}
	return "", false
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
