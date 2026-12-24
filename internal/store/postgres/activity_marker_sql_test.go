package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// markerPayloadTests are the SQL spellings of a payload test. The narrow
// and wide passes and the lifecycle pass's column selection hold none of
// them (component-web-task-surfaces invariant 19).
var markerPayloadTests = []string{"payload_json->", "jsonb_object_keys", "jsonb_typeof(event_payload", "strpos(", "octet_length(", " ~ ", "lower("}

// markerWithoutCompact is the statement text with the compact payload
// column removed. The column names the snapshot keys only to delete them.
func markerWithoutCompact(query string) string { return strings.ReplaceAll(query, markerCompact, "") }

// TestMarkerFoldQueryShape pins the PostgreSQL marker statements: the
// placeholders read $1 to $n in text order, one per argument, and no
// snapshot body key is named outside the compact payload. The narrow pass
// selects the forge kinds and bounces of the page and the review kinds of
// review tasks by kind and task alone. The lifecycle pass binds task and
// job pairs, never an order ID, and materializes its candidates before any
// payload test. The submission pass reads only updates, and the request
// claim pass binds a per-task fence.
func TestMarkerFoldQueryShape(t *testing.T) {
	in := store.MarkerFoldInput{Workspace: "ws", Page: []string{"task", "other"}, ReviewTasks: []string{"task"}, LiveReviewTasks: []string{"task"},
		OpenReviewOrders: []store.MarkerReviewOrder{{TaskID: "task", ID: "order-1", JobID: "job-1"}, {TaskID: "task", ID: `odd"id`, JobID: "job-2"}}, Now: time.Unix(10, 5)}
	placeholder := regexp.MustCompile(`\$([0-9]+)`)
	check := func(name, query string, args []any) string {
		t.Helper()
		matches := placeholder.FindAllStringSubmatch(query, -1)
		if len(matches) != len(args) {
			t.Errorf("%s statement holds %d placeholders for %d arguments", name, len(matches), len(args))
		}
		for i, match := range matches {
			if n, _ := strconv.Atoi(match[1]); n != i+1 {
				t.Fatalf("%s statement's placeholder %d is $%d, want $%d", name, i+1, n, i+1)
			}
		}
		outside := markerWithoutCompact(query)
		if strings.Contains(outside, "governance_snapshot'") || strings.Contains(outside, "served_requirement_snapshot'") {
			t.Errorf("%s statement names a snapshot body key outside the compact payload", name)
		}
		for _, arg := range args {
			if value, ok := arg.(string); ok && (value == "order-1" || value == `odd"id`) {
				t.Fatalf("%s statement binds the order ID %q", name, value)
			}
			if values, ok := arg.([]string); ok {
				for _, value := range values {
					if value == "order-1" || value == `odd"id` {
						t.Fatalf("%s statement binds the order ID %q", name, value)
					}
				}
			}
		}
		return strings.Join(strings.Fields(outside), " ")
	}
	noPayloadTest := func(name, flat string) {
		t.Helper()
		for _, test := range markerPayloadTests {
			if strings.Contains(flat, test) {
				t.Fatalf("%s statement tests a payload with %q", name, test)
			}
		}
	}

	query, args := markerFoldQuery(in)
	flat := check("narrow", query, args)
	noPayloadTest("narrow", flat)
	for _, kind := range append(append([]string{"pipeline.bounced", "work_order.released", "review.completed", "review.accepted", "task.setup.changed", "verification.delivery_planned", "verification.delivery_failed", "verification.delivery_retry", "verification.delivery_published"}, store.MarkerReviewRoundKinds...), store.MarkerForgePageKinds()...) {
		if !strings.Contains(flat, "'"+kind+"'") {
			t.Errorf("narrow statement does not select %s", kind)
		}
	}
	for _, kind := range []string{"work_order.claimed", "work_order.lease_renewed", "work_order.updated"} {
		if strings.Contains(flat, "'"+kind+"'") {
			t.Errorf("narrow statement selects %s", kind)
		}
	}
	if !reflect.DeepEqual(args, []any{"ws", []string{"task", "other"}, []string{"task"}}) {
		t.Fatalf("narrow arguments = %#v, want workspace, page, and review tasks", args)
	}
	plain := in
	plain.ReviewTasks = nil
	query, args = markerFoldQuery(plain)
	if flat = check("narrow without review tasks", query, args); strings.Contains(flat, "'review.completed'") || len(args) != 2 {
		t.Fatalf("a page without review tasks selects review kinds: %s %#v", flat, args)
	}

	pairs := markerReviewPairsOf(in)
	query, args = markerLifecycleQuery(in, pairs)
	flat = check("lifecycle", query, args)
	if !reflect.DeepEqual(args[:3], []any{[]string{"task", "task"}, []string{"job-1", "job-2"}, "ws"}) {
		t.Fatalf("lifecycle arguments = %#v, want the task list, the job list, and the workspace", args[:3])
	}
	scopeStart, scopeEnd := strings.Index(flat, "scoped_rows AS MATERIALIZED ("), strings.Index(flat, "keyed_rows AS (")
	if scopeStart < 0 || scopeEnd < scopeStart {
		t.Fatalf("lifecycle statement does not materialize its candidates before the key scan: %s", flat)
	}
	scope := flat[scopeStart:scopeEnd]
	noPayloadTest("lifecycle candidate", scope)
	for _, want := range []string{"JOIN review_jobs j ON j.task_id=e.task_id AND j.job_id=e.job_id", "e.kind IN ('work_order.claimed','work_order.lease_renewed')"} {
		if !strings.Contains(scope, want) {
			t.Fatalf("lifecycle candidates do not hold %q: %s", want, scope)
		}
	}
	if !strings.Contains(flat, "claim_horizon_rank>1") {
		t.Fatal("the reduced lifecycle statement does not reduce claims")
	}
	full := in
	full.KeepAllClaims = true
	query, args = markerLifecycleQuery(full, pairs)
	if flat = check("lifecycle read-back", query, args); strings.Contains(flat, "claim_horizon_rank>1") {
		t.Fatal("the lifecycle read-back statement still reduces claims")
	}

	query, args = markerSubmissionQuery("ws", []string{"task"})
	flat = check("submissions", query, args)
	noPayloadTest("submissions", flat)
	if !strings.Contains(flat, "AND e.kind='work_order.updated'") || !reflect.DeepEqual(args, []any{"ws", []string{"task"}}) {
		t.Fatalf("submission statement = %s %#v", flat, args)
	}

	fence := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 3600))
	query, args = markerRequestClaimQuery("ws", []markerClaimNeed{{taskID: "task", since: fence}, {taskID: "other", since: fence.Add(time.Hour)}})
	flat = check("request claims", query, args)
	noPayloadTest("request claims", flat)
	for _, want := range []string{"unnest($1::text[],$2::timestamptz[]) AS f(task_id,fence) ON f.task_id=e.task_id", "e.kind='work_order.claimed' AND e.at>=f.fence"} {
		if !strings.Contains(flat, want) {
			t.Fatalf("request claim statement does not hold %q: %s", want, flat)
		}
	}
	if !reflect.DeepEqual(args, []any{[]string{"task", "other"}, []time.Time{fence.UTC(), fence.Add(time.Hour).UTC()}, "ws"}) {
		t.Fatalf("request claim arguments = %#v, want each task with its own fence", args)
	}
}

// markerFoldCall is one pass a fake scanner served.
type markerFoldCall struct {
	pass markerFoldPass
	args []any
}

// fakeMarkerFold serves each pass from canned rows and records the calls.
type fakeMarkerFold struct {
	rows  map[markerFoldPass][]store.MarkerFoldRow
	fail  markerFoldPass
	calls []markerFoldCall
}

var errMarkerPass = errors.New("marker pass failed")

func (f *fakeMarkerFold) scan(_ context.Context, pass markerFoldPass, _ string, args []any) ([]store.MarkerFoldRow, error) {
	f.calls = append(f.calls, markerFoldCall{pass: pass, args: args})
	if pass == f.fail {
		// A failed pass can have scanned rows before its error; the read
		// must still return none of them.
		return f.rows[pass], errMarkerPass
	}
	return f.rows[pass], nil
}

func (f *fakeMarkerFold) passes() []markerFoldPass {
	out := make([]markerFoldPass, len(f.calls))
	for i, call := range f.calls {
		out[i] = call.pass
	}
	return out
}

func (f *fakeMarkerFold) argsOf(pass markerFoldPass) []any {
	for _, call := range f.calls {
		if call.pass == pass {
			return call.args
		}
	}
	return nil
}

// fakeMarkerFoldTx is a markerFoldTx over a fakeMarkerFold.
type fakeMarkerFoldTx struct {
	fold       *fakeMarkerFold
	commitErr  error
	committed  bool
	rolledBack bool
}

func (t *fakeMarkerFoldTx) scan(ctx context.Context, query string, args []any) ([]store.MarkerFoldRow, error) {
	pass := markerPassNarrow
	switch {
	case strings.Contains(query, "scoped_rows AS MATERIALIZED") && strings.Contains(query, "claim_horizon_rank>1"):
		pass = markerPassLifecycle
	case strings.Contains(query, "scoped_rows AS MATERIALIZED"):
		pass = markerPassLifecycleReadBack
	case strings.Contains(query, "e.kind='work_order.updated'"):
		pass = markerPassSubmissions
	case strings.Contains(query, "AS f(task_id,fence)"):
		pass = markerPassRequestClaims
	}
	return t.fold.scan(ctx, pass, query, args)
}
func (t *fakeMarkerFoldTx) commit(context.Context) error { t.committed = true; return t.commitErr }
func (t *fakeMarkerFoldTx) rollback(context.Context)     { t.rolledBack = true }

func markerRow(id int64, taskID, jobID, kind, payload string, at time.Time) store.MarkerFoldRow {
	return store.MarkerFoldRow{Event: core.Event{ID: id, TaskID: taskID, JobID: jobID, Kind: kind, Payload: json.RawMessage(payload), At: at}}
}

// TestMarkerFoldReadPasses pins which passes the PostgreSQL fold read runs
// and what each binds: the narrow pass always, the lifecycle pass only for
// distinct task and job pairs of open review orders, the submission pass
// only for tasks with a merge failure, and the request claim pass only for
// tasks with a user change request, each with its own last request as its
// fence. A failed claim read-back check replaces the reduced lifecycle rows.
// The result holds each event once, in (at, id) order, without the bounces
// and updates the folds cannot act on. Every begin, pass, read-back, and
// commit error fails the read with no events.
func TestMarkerFoldReadPasses(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	at := func(seconds int) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	request := `{"source":"` + store.UserRequestChangesSource + `"}`
	implementClaim := `{"id":"a-implement-2","stage":"implement","lease_expires_at":"2026-03-01T13:00:00Z"}`
	submission := `{"id":"d-implement-1","stage":"implement","state":"submitted","head_sha":"abc"}`
	in := store.MarkerFoldInput{
		Workspace: "ws", Page: []string{"a", "b", "c", "d", "a"}, ReviewTasks: []string{"b", "c"}, LiveReviewTasks: []string{"b", "c"},
		OpenReviewOrders: []store.MarkerReviewOrder{
			{TaskID: "b", ID: "b-review-1", JobID: "b-job"}, {TaskID: "b", ID: "b-review-2", JobID: "b-job"},
			{TaskID: "c", ID: "c-review-1"}, {TaskID: "c", ID: "c-review-2", JobID: "c-job"},
		},
		Now: base,
	}
	narrow := []store.MarkerFoldRow{
		markerRow(9, "a", "", "pipeline.bounced", `{"source":"review"}`, at(9)),
		markerRow(3, "a", "", "pipeline.bounced", request, at(3)),
		markerRow(5, "a", "", "pipeline.bounced", request, at(5)),
		markerRow(7, "a", "", "pipeline.bounced", `{"Source":"`+store.UserRequestChangesSource+`","source":5}`, at(7)),
		markerRow(4, "d", "", "merge.failed", `[1]`, at(4)),
		markerRow(6, "b", "b-job", "review.completed", `{"id":"b-review-1"}`, at(6)),
	}
	lifecycle := []store.MarkerFoldRow{
		markerRow(20, "b", "b-job", "work_order.claimed", `{"id":"b-review-1","lease_expires_at":"2026-03-01T13:00:00Z"}`, at(20)),
		markerRow(21, "b", "b-job", "work_order.lease_renewed", `{"lease_expires_at":"2026-03-01T14:00:00Z"}`, at(21)),
	}
	readBack := []store.MarkerFoldRow{
		markerRow(19, "b", "b-job", "work_order.claimed", `{"id":"b-review-1","lease_expires_at":"2026-03-01T12:30:00Z"}`, at(19)),
		markerRow(20, "b", "b-job", "work_order.claimed", `{"id":"b-review-1","lease_expires_at":5}`, at(20)),
	}
	submissions := []store.MarkerFoldRow{
		markerRow(2, "d", "d-job", "work_order.updated", submission, at(2)),
		markerRow(8, "d", "d-job", "work_order.updated", `{"id":"d-implement-1","stage":"implement","state":"claimed"}`, at(8)),
		markerRow(10, "d", "d-job", "work_order.updated", submission, at(10)),
	}
	requests := []store.MarkerFoldRow{
		markerRow(11, "a", "a-job", "work_order.claimed", implementClaim, at(5)),
		markerRow(12, "a", "a-job", "work_order.claimed", implementClaim, at(12)),
		markerRow(20, "b", "b-job", "work_order.claimed", `{"id":"b-review-1","lease_expires_at":"2026-03-01T13:00:00Z"}`, at(20)),
	}
	ids := func(events []core.Event) []int64 {
		out := make([]int64, len(events))
		for i, event := range events {
			out[i] = event.ID
		}
		return out
	}

	t.Run("guards and bindings", func(t *testing.T) {
		requestNarrow := append(append([]store.MarkerFoldRow(nil), narrow...), markerRow(30, "b", "", "pipeline.bounced", request, at(18)))
		fold := &fakeMarkerFold{rows: map[markerFoldPass][]store.MarkerFoldRow{
			markerPassNarrow: requestNarrow, markerPassLifecycle: lifecycle, markerPassSubmissions: submissions, markerPassRequestClaims: requests,
		}}
		events, err := markerFoldPasses(ctx, in, fold.scan)
		if err != nil {
			t.Fatal(err)
		}
		if want := []markerFoldPass{markerPassNarrow, markerPassLifecycle, markerPassSubmissions, markerPassRequestClaims}; !reflect.DeepEqual(fold.passes(), want) {
			t.Fatalf("passes = %v, want %v", fold.passes(), want)
		}
		// Distinct task and job pairs; an order without a job binds none.
		if args := fold.argsOf(markerPassLifecycle); !reflect.DeepEqual(args[:2], []any{[]string{"b", "c"}, []string{"b-job", "c-job"}}) {
			t.Fatalf("lifecycle pairs = %#v", args[:2])
		}
		if args := fold.argsOf(markerPassSubmissions); !reflect.DeepEqual(args, []any{"ws", []string{"d"}}) {
			t.Fatalf("submission arguments = %#v, want only the task with a merge failure", args)
		}
		// Each task's fence is its own last genuine request: a later bounce
		// that only resembles one sets nothing.
		if args := fold.argsOf(markerPassRequestClaims); !reflect.DeepEqual(args[:2], []any{[]string{"a", "b"}, []time.Time{at(5), at(18)}}) {
			t.Fatalf("request claim arguments = %#v", args[:2])
		}
		// One copy of each event, in (at, id) order, without the bounces and
		// updates the folds cannot act on.
		if got, want := ids(events), []int64{2, 3, 4, 5, 11, 6, 10, 12, 30, 20, 21}; !reflect.DeepEqual(got, want) {
			t.Fatalf("event IDs = %v, want %v", got, want)
		}
	})

	t.Run("no pass without its trigger", func(t *testing.T) {
		quiet := store.MarkerFoldInput{Workspace: "ws", Page: []string{"a"}, ReviewTasks: []string{"a"}, LiveReviewTasks: []string{"a"},
			OpenReviewOrders: []store.MarkerReviewOrder{{TaskID: "a", ID: "a-review-1"}}, Now: base}
		fold := &fakeMarkerFold{rows: map[markerFoldPass][]store.MarkerFoldRow{markerPassNarrow: {
			markerRow(1, "a", "", "pipeline.bounced", `{"source":"review"}`, at(1)),
			markerRow(2, "a", "", "merge.confirmed", `{}`, at(2)),
		}}}
		events, err := markerFoldPasses(ctx, quiet, fold.scan)
		if err != nil {
			t.Fatal(err)
		}
		if want := []markerFoldPass{markerPassNarrow}; !reflect.DeepEqual(fold.passes(), want) {
			t.Fatalf("passes = %v, want only the narrow pass", fold.passes())
		}
		if got := ids(events); !reflect.DeepEqual(got, []int64{2}) {
			t.Fatalf("event IDs = %v, want the forge row alone", got)
		}
	})

	t.Run("read-back replaces the reduced lifecycle rows", func(t *testing.T) {
		reduced := []store.MarkerFoldRow{markerRow(20, "b", "b-job", "work_order.claimed", `{"id":"b-review-1","lease_expires_at":5}`, at(20))}
		reduced[0].Dropped = 1
		fold := &fakeMarkerFold{rows: map[markerFoldPass][]store.MarkerFoldRow{markerPassLifecycle: reduced, markerPassLifecycleReadBack: readBack}}
		events, err := markerFoldPasses(ctx, in, fold.scan)
		if err != nil {
			t.Fatal(err)
		}
		if want := []markerFoldPass{markerPassNarrow, markerPassLifecycle, markerPassLifecycleReadBack}; !reflect.DeepEqual(fold.passes(), want) {
			t.Fatalf("passes = %v, want %v", fold.passes(), want)
		}
		if !reflect.DeepEqual(fold.argsOf(markerPassLifecycleReadBack)[:2], fold.argsOf(markerPassLifecycle)[:2]) {
			t.Fatal("the read-back reads another selection than the reduced pass")
		}
		if got := ids(events); !reflect.DeepEqual(got, []int64{19, 20}) || string(events[1].Payload) != `{"id":"b-review-1","lease_expires_at":5}` {
			t.Fatalf("events = %+v, want only the read-back rows", events)
		}
		// A read that already keeps every claim reads nothing back.
		keep := in
		keep.KeepAllClaims = true
		fold = &fakeMarkerFold{rows: map[markerFoldPass][]store.MarkerFoldRow{markerPassLifecycle: reduced}}
		if _, err = markerFoldPasses(ctx, keep, fold.scan); err != nil {
			t.Fatal(err)
		}
		if want := []markerFoldPass{markerPassNarrow, markerPassLifecycle}; !reflect.DeepEqual(fold.passes(), want) {
			t.Fatalf("keep-all passes = %v, want %v", fold.passes(), want)
		}
	})

	t.Run("errors return no events", func(t *testing.T) {
		reduced := []store.MarkerFoldRow{markerRow(20, "b", "b-job", "work_order.claimed", `{}`, at(20))}
		reduced[0].Dropped = 1
		rows := map[markerFoldPass][]store.MarkerFoldRow{
			markerPassNarrow: narrow, markerPassLifecycle: reduced, markerPassLifecycleReadBack: readBack,
			markerPassSubmissions: submissions, markerPassRequestClaims: requests,
		}
		for _, pass := range []markerFoldPass{markerPassNarrow, markerPassLifecycle, markerPassLifecycleReadBack, markerPassSubmissions, markerPassRequestClaims} {
			fold := &fakeMarkerFold{rows: rows, fail: pass}
			tx := &fakeMarkerFoldTx{fold: fold}
			events, err := markerFoldRead(ctx, in, func(context.Context) (markerFoldTx, error) { return tx, nil })
			if !errors.Is(err, errMarkerPass) || events != nil {
				t.Fatalf("%s failure: events=%v err=%v, want no events and the error", pass, events, err)
			}
			if tx.committed || !tx.rolledBack {
				t.Fatalf("%s failure committed=%t rolled back=%t", pass, tx.committed, tx.rolledBack)
			}
		}
		errBegin := errors.New("begin failed")
		if events, err := markerFoldRead(ctx, in, func(context.Context) (markerFoldTx, error) { return nil, errBegin }); !errors.Is(err, errBegin) || events != nil {
			t.Fatalf("begin failure: events=%v err=%v", events, err)
		}
		errCommit := errors.New("commit failed")
		tx := &fakeMarkerFoldTx{fold: &fakeMarkerFold{rows: rows}, commitErr: errCommit}
		if events, err := markerFoldRead(ctx, in, func(context.Context) (markerFoldTx, error) { return tx, nil }); !errors.Is(err, errCommit) || events != nil {
			t.Fatalf("commit failure: events=%v err=%v", events, err)
		}
		tx = &fakeMarkerFoldTx{fold: &fakeMarkerFold{rows: rows}}
		events, err := markerFoldRead(ctx, in, func(context.Context) (markerFoldTx, error) { return tx, nil })
		if err != nil || len(events) == 0 || !tx.committed {
			t.Fatalf("successful read: events=%d err=%v committed=%t", len(events), err, tx.committed)
		}
		began := false
		events, err = markerFoldRead(ctx, store.MarkerFoldInput{Workspace: "ws", Page: []string{}}, func(context.Context) (markerFoldTx, error) { began = true; return tx, nil })
		if err != nil || began || events == nil || len(events) != 0 {
			t.Fatalf("empty page: began=%t events=%v err=%v, want no transaction and no events", began, events, err)
		}
	})
}
