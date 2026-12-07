package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// fixStore wraps the memory backend for the fix check tests. It records the
// admissions and the due queries the check makes, can refuse or fail an
// admission, fail the comparison record or the save, and run a hook when the
// save starts.
type fixStore struct {
	store.Backend
	mu         sync.Mutex
	admissions []store.FeedbackComparisonKey
	refuse     func(store.FeedbackComparisonKey) bool
	admitErr   func(store.FeedbackComparisonKey) error
	recordErr  error
	saveErr    error
	onSave     func()
	dueQueries []store.FeedbackFixCheckDueQuery
	dueIDs     [][]string
}

func (s *fixStore) AdmitFeedbackComparisons(ctx context.Context, keys []store.FeedbackComparisonKey, now time.Time, most int) ([]store.FeedbackComparisonKey, error) {
	s.mu.Lock()
	s.admissions = append(s.admissions, keys...)
	refuse, admitErr := s.refuse, s.admitErr
	s.mu.Unlock()
	for _, key := range keys {
		if admitErr != nil {
			if err := admitErr(key); err != nil {
				return nil, err
			}
		}
		if refuse != nil && refuse(key) {
			return []store.FeedbackComparisonKey{}, nil
		}
	}
	return s.Backend.AdmitFeedbackComparisons(ctx, keys, now, most)
}

func (s *fixStore) RecordFeedbackComparisons(ctx context.Context, comparisons []store.FeedbackComparison) error {
	s.mu.Lock()
	err := s.recordErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Backend.RecordFeedbackComparisons(ctx, comparisons)
}

func (s *fixStore) SaveFeedbackFixCheck(ctx context.Context, save store.FeedbackFixCheckSave) (bool, error) {
	s.mu.Lock()
	hook, err := s.onSave, s.saveErr
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return false, err
	}
	return s.Backend.SaveFeedbackFixCheck(ctx, save)
}

func (s *fixStore) ListDueFeedbackFixChecks(ctx context.Context, query store.FeedbackFixCheckDueQuery) ([]store.FeedbackReport, error) {
	due, err := s.Backend.ListDueFeedbackFixChecks(ctx, query)
	ids := []string{}
	for _, report := range due {
		ids = append(ids, report.ID)
	}
	s.mu.Lock()
	s.dueQueries = append(s.dueQueries, query)
	s.dueIDs = append(s.dueIDs, ids)
	s.mu.Unlock()
	return due, err
}

// fixAdmissions counts the admissions of the fix check whose head starts
// with prefix, or whose base is a full commit for the comparison.
func (s *fixStore) fixAdmissions(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, key := range s.admissions {
		if (prefix == "compare" && key.Base != "") || (prefix != "compare" && strings.HasPrefix(key.Head, prefix)) {
			n++
		}
	}
	return n
}

func (h *fixHarness) held() bool {
	_, held := h.server.feedbackWorker().backoff.forgeHold("alpha", h.clock())
	return held
}

func (h *fixHarness) hold(until time.Time) {
	h.server.feedbackWorker().backoff.recordRateLimit("alpha", github.RateLimitedError(until, errors.New("limited by another job")), h.clock())
}

// TestFeedbackFixCheckSentReadOutcomeIsFinal covers finding 1 of review
// round 1 and its class at every forge read of the check: once a read was
// sent, its outcome is what the attempt ends with. A rate limit ends the
// attempt at once, and the workspace hold is in place before any store call.
// No later admission refusal, admission failure, hold, or failed store write
// replaces or drops a sent read's outcome. An attempt that starts under an
// existing hold sends nothing and stores nothing.
func TestFeedbackFixCheckSentReadOutcomeIsFinal(t *testing.T) {
	statusErr := func() error { return github.StatusError(http.StatusBadGateway, errors.New("bad gateway")) }
	twoCandidates := func(h *fixHarness) {
		h.setRepos(config.Repo{Name: "app", URL: "https://example.test/app", Base: "main", GitHub: "acme/app"}, config.Repo{Name: "web", URL: "https://example.test/web", Base: "main", GitHub: "acme/web"})
		h.fix.commits["acme/web|"+fixResolved] = fixResolved
	}
	noRepository := func(e *store.FeedbackReportEntry) { e.Repository = "" }
	type want struct {
		answer, reason string
		retryLater     bool
		// webReads, resolveAdmissions, compares, and baseReads are the
		// forge calls and admissions the attempt makes.
		webReads, resolveAdmissions, compares, baseReads int
		heldAtSave, stored                               bool
	}
	cases := []struct {
		name  string
		setup func(h *fixHarness, st *fixStore, retry time.Time) core.Task
		edit  func(*store.FeedbackReportEntry)
		want  want
	}{
		{name: "a rate limit on the first of two candidates ends the attempt", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			twoCandidates(h)
			h.fix.readErrors["acme/app"] = github.RateLimitedError(retry, errors.New("rate limited"))
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{reason: string(github.ForgeRateLimited), retryLater: true, resolveAdmissions: 1, heldAtSave: true, stored: true}},
		{name: "a rate limit stays held when the save fails", setup: func(h *fixHarness, st *fixStore, retry time.Time) core.Task {
			twoCandidates(h)
			h.fix.readErrors["acme/app"] = github.RateLimitedError(retry, errors.New("rate limited"))
			st.saveErr = errors.New("store unavailable")
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{resolveAdmissions: 1, heldAtSave: true}},
		{name: "a failure, then a refused admission of the next candidate", setup: func(h *fixHarness, st *fixStore, _ time.Time) core.Task {
			twoCandidates(h)
			h.fix.readErrors["acme/app"] = statusErr()
			st.refuse = func(key store.FeedbackComparisonKey) bool { return key.Repository == "acme/web" }
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 2, stored: true}},
		{name: "a failure, then a failed admission of the next candidate", setup: func(h *fixHarness, st *fixStore, _ time.Time) core.Task {
			twoCandidates(h)
			h.fix.readErrors["acme/app"] = statusErr()
			st.admitErr = func(key store.FeedbackComparisonKey) error {
				if key.Repository == "acme/web" {
					return errors.New("admission store unavailable")
				}
				return nil
			}
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 2, stored: true}},
		{name: "a failure, then a hold before the next candidate", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			twoCandidates(h)
			h.fix.readErrors["acme/app"] = statusErr()
			h.fix.afterRead = func(slug, _ string) {
				if slug == "acme/app" {
					h.hold(retry)
				}
			}
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 2, heldAtSave: true, stored: true}},
		{name: "an attempt that starts under an existing hold stores nothing", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			twoCandidates(h)
			h.hold(retry)
			return h.fixTask("acme/app", fixResolved)
		}, edit: noRepository, want: want{}},
		{name: "a rate-limited comparison ends the attempt before any merge commit read", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			h.fix.compareErr = github.RateLimitedError(retry, errors.New("rate limited"))
			return h.fixTask("acme/app", fixMerge)
		}, want: want{reason: string(github.ForgeRateLimited), retryLater: true, resolveAdmissions: 1, compares: 1, heldAtSave: true, stored: true}},
		{name: "a 404 comparison, then a refused merge commit admission", setup: func(h *fixHarness, st *fixStore, _ time.Time) core.Task {
			st.refuse = func(key store.FeedbackComparisonKey) bool { return strings.HasPrefix(key.Head, feedbackFixBasePrefix) }
			return h.fixTask("acme/app", fixMerge)
		}, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 1, compares: 1, stored: true}},
		{name: "a 404 comparison, then a failed merge commit admission", setup: func(h *fixHarness, st *fixStore, _ time.Time) core.Task {
			st.admitErr = func(key store.FeedbackComparisonKey) error {
				if strings.HasPrefix(key.Head, feedbackFixBasePrefix) {
					return errors.New("admission store unavailable")
				}
				return nil
			}
			return h.fixTask("acme/app", fixMerge)
		}, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 1, compares: 1, stored: true}},
		{name: "a 404 comparison, then a hold before the merge commit read", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			h.fix.afterCompare = func() { h.hold(retry) }
			return h.fixTask("acme/app", fixMerge)
		}, want: want{reason: string(github.ForgeStatus), resolveAdmissions: 1, compares: 1, heldAtSave: true, stored: true}},
		{name: "a rate-limited merge commit read ends the attempt with its own failure", setup: func(h *fixHarness, _ *fixStore, retry time.Time) core.Task {
			h.fix.baseReadErr = github.RateLimitedError(retry, errors.New("rate limited"))
			return h.fixTask("acme/app", fixMerge)
		}, want: want{reason: string(github.ForgeRateLimited), retryLater: true, resolveAdmissions: 1, compares: 1, baseReads: 1, heldAtSave: true, stored: true}},
		{name: "an answered comparison whose record write fails keeps the answer", setup: func(h *fixHarness, st *fixStore, _ time.Time) core.Task {
			h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareAhead
			st.recordErr = errors.New("comparison store unavailable")
			return h.fixTask("acme/app", fixMerge)
		}, want: want{answer: store.FeedbackFixContains, resolveAdmissions: 1, compares: 1, stored: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFixHarness(t)
			st := &fixStore{Backend: h.st}
			h.server.Store = st
			retry := h.clock().Add(30 * time.Minute)
			task := c.setup(h, st, retry)
			heldAtSave := false
			st.mu.Lock()
			st.onSave = func() { heldAtSave = h.held() }
			st.mu.Unlock()
			report := h.check(h.fixReport("crash", task, c.edit))
			entries := fixEntries(report)
			if !c.want.stored {
				if len(entries) != 0 {
					t.Fatalf("entries=%+v, want none stored", entries)
				}
			} else if len(entries) != 1 || entries[0].Answer != c.want.answer || entries[0].Reason != c.want.reason {
				t.Fatalf("entries=%+v, want answer %q reason %q", entries, c.want.answer, c.want.reason)
			}
			if c.want.retryLater {
				until, _ := store.FeedbackFixKeptUntil(entries[0])
				// The stored retry time is GitHub's, rounded up to the stored
				// microsecond, so the reason is never dropped before it.
				stored := store.EnvironmentTime(retry).Add(time.Microsecond)
				if entries[0].RetryAt == nil || !entries[0].RetryAt.Equal(stored) || !until.Equal(stored) || until.Before(retry) {
					t.Fatalf("entry=%+v kept until %v, want GitHub's later retry time %v", entries[0], until, retry)
				}
			}
			if heldAtSave != c.want.heldAtSave {
				t.Fatalf("held when the save started=%v, want %v", heldAtSave, c.want.heldAtSave)
			}
			if c.name == "a rate limit stays held when the save fails" && !h.held() {
				t.Fatal("a failed save hid the rate limit: the workspace is not held")
			}
			if got := h.fix.reads["acme/web|"+fixResolved[:7]]; got != c.want.webReads {
				t.Fatalf("second candidate reads=%d, want %d", got, c.want.webReads)
			}
			if got := st.fixAdmissions(feedbackFixResolvePrefix); got != c.want.resolveAdmissions {
				t.Fatalf("candidate admissions=%d, want %d", got, c.want.resolveAdmissions)
			}
			if _, compares := h.fix.calls(); compares != c.want.compares {
				t.Fatalf("comparisons=%d, want %d", compares, c.want.compares)
			}
			if got := h.fix.reads["acme/app|"+fixMerge]; got != c.want.baseReads {
				t.Fatalf("merge commit reads=%d, want %d", got, c.want.baseReads)
			}
		})
	}
}

// TestFeedbackFixCheckReportUploadSelectsItsKeys covers finding 2 of review
// round 1: the report route's check selects only the accepted batch's keys
// in the store, and only a watcher signal selects the whole environment.
func TestFeedbackFixCheckReportUploadSelectsItsKeys(t *testing.T) {
	h := newFixHarness(t)
	st := &fixStore{Backend: h.st}
	h.server.Store = st
	task := h.fixTask("acme/app", fixResolved)
	first := h.fixReport("first", task, nil)
	second := h.fixReport("second", task, nil)
	h.fixReport("third", task, nil)
	h.advance(feedbackSignalWindow)
	if code := h.acceptReport(reportBody(reportEntryJSON("first", `"repository":"app","commit":"abcdef0"`), reportEntryJSON("second", `"repository":"app","commit":"abcdef0"`))).Code; code != http.StatusAccepted {
		t.Fatalf("report status=%d", code)
	}
	h.settle()
	st.mu.Lock()
	queries, selected := slices.Clone(st.dueQueries), slices.Clone(st.dueIDs)
	st.dueQueries, st.dueIDs = nil, nil
	st.mu.Unlock()
	want := []string{first.ID, second.ID}
	slices.Sort(want)
	if len(queries) != 1 || queries[0].WholeEnvironment || fmt.Sprint(slices.Sorted(slices.Values(queries[0].Keys))) != fmt.Sprint([]string{"first", "second"}) || fmt.Sprint(selected[0]) != fmt.Sprint(want) {
		t.Fatalf("report route due queries=%+v selected=%v, want the batch's two keys and their reports", queries, selected)
	}
	h.advance(time.Minute + feedbackSignalWindow)
	h.accept(feedbackMinimalSignal)
	h.settle()
	st.mu.Lock()
	queries = slices.Clone(st.dueQueries)
	st.mu.Unlock()
	if len(queries) != 1 || !queries[0].WholeEnvironment || len(queries[0].Keys) != 0 {
		t.Fatalf("watcher signal due queries=%+v, want one query of the whole environment", queries)
	}
}

// TestFeedbackFixStatusOneLoadPerAnswer covers finding 3 of review round 1
// and its class: on every read path one answer loads the merge facts and the
// live-status inputs once. A fresh MCP page reuses the view of its candidate
// set and asks only for its admitted reports. A snapshot follow-up reads its
// current records in one batch. A report with no fix task leaves fix_status
// out (finding 4).
//
// Each measured request starts with the feedback worker idle, and each count
// read or reset waits for it. A read can ask for background linking work and
// fix checks (component-next-action invariant 23), and it does not wait for
// them. A job that one request leaves queued can then run during the next
// request. For example, the HTTP list asks for the linking of the report with
// no fix task. When that job's store write lands during the Inbox read, its
// workspace notice makes the Inbox response memo build again. That answer
// then loads the merge facts and the live-status inputs twice. The counter
// leaves out the job's own reads, because the job runs as the system.
func TestFeedbackFixStatusOneLoadPerAnswer(t *testing.T) {
	early, merge, deployed := readsCommit("a1a1a1a1"), readsCommit("b2b2b2b2"), readsCommit("c3c3c3c3")
	h := &fixHarness{reportRoutesHarness: &reportRoutesHarness{readsHarness: newReadsHarness(t, early, merge, deployed)}}
	h.userCtx = store.WithActor(h.ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser})
	t.Cleanup(h.settle)
	h.advance(feedbackSignalWindow)
	h.accept(feedbackSignalBody("api", deployed))
	h.settle()
	// The report with no fix task is the oldest, so the first MCP page of
	// one is a report with a fix task.
	plain := h.storeReport("plain", nil)
	fix := h.merged(h.ctx, merge, "")
	fixed := []store.FeedbackReport{}
	for i := range 3 {
		report := h.storeReport(fmt.Sprintf("crash-%d", i), func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", early[:12] })
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})
		fixed = append(fixed, h.reportByKey(report.Key))
	}
	counting := &fixReadCountingStore{Backend: h.st, reads: map[string]int{}}
	h.server.Store = counting
	asked := map[string]int{}
	var mu sync.Mutex
	h.server.feedbackFixAsked = func(_, reportID string) {
		mu.Lock()
		defer mu.Unlock()
		asked[reportID]++
	}
	takeAsked := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := asked
		asked = map[string]int{}
		return out
	}
	requireOneLoad := func(path string) {
		t.Helper()
		reads := counting.total()
		if reads["ListFeedbackMergedTasks"] != 1 || reads["ReadFeedbackInputs"] != 1 || reads["merged tasks read with no ID"] != 0 {
			t.Fatalf("%s: store reads=%v, want one merged-task read and one live-input load", path, reads)
		}
	}
	// A fresh MCP page of one, while every check is due: one load, and an
	// ask for the admitted report only.
	h.settle()
	page := readAs(t, h.handler, h.manager(), "list_feedback_reports", map[string]any{"workspace_id": "alpha", "limit": 1})
	if len(page.Items) != 1 || page.Snapshot == "" {
		t.Fatalf("fresh MCP page=%+v", page)
	}
	var item map[string]any
	if err := json.Unmarshal(page.Items[0], &item); err != nil {
		t.Fatal(err)
	}
	h.settle()
	requireOneLoad("fresh MCP page")
	if got := takeAsked(); len(got) != 1 || got[item["id"].(string)] != 1 {
		t.Fatalf("fresh MCP page asked %v, want only its admitted report %v", got, item["id"])
	}
	// A snapshot follow-up: the current records of its page, in one batch.
	follow := readAs(t, h.handler, h.manager(), "list_feedback_reports", map[string]any{"workspace_id": "alpha", "limit": 1, "offset": 1, "snapshot": page.Snapshot})
	if len(follow.Items) != 1 {
		t.Fatalf("snapshot follow-up=%+v", follow)
	}
	h.settle()
	requireOneLoad("MCP snapshot follow-up")
	takeAsked()
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports", "")
	h.settle()
	requireOneLoad("HTTP list")
	h.detail(fixed[0].ID)
	h.settle()
	requireOneLoad("HTTP single read")
	h.want(http.StatusOK, http.MethodPut, "/v1/feedback-reports/"+fixed[0].ID+"/fix-task", fmt.Sprintf(`{"task_id":%q}`, fix.ID))
	h.settle()
	requireOneLoad("act answer")
	// The Inbox item: a closed report that a later entry reopens.
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: fixed[1].ID, Reason: "fixed"})
	h.advance(time.Minute)
	h.storeReport(fixed[1].Key, func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", early[:12] })
	h.settle()
	counting.total()
	h.inbox("")
	h.settle()
	requireOneLoad("Inbox")
	// Finding 4: no fix task, no fix_status member, on the HTTP read and in
	// MCP.
	if served := h.detail(plain.ID); served["id"] != plain.ID {
		t.Fatalf("plain report=%v", served)
	} else if _, present := served["fix_status"]; present {
		t.Fatalf("a report with no fix task serves fix_status: %v", served["fix_status"])
	}
	all := readAs(t, h.handler, h.manager(), "list_feedback_reports", map[string]any{"workspace_id": "alpha"})
	for _, raw := range all.Items {
		var served map[string]any
		if err := json.Unmarshal(raw, &served); err != nil {
			t.Fatal(err)
		}
		if _, present := served["fix_status"]; present != (served["id"] != plain.ID) {
			t.Fatalf("MCP item %v: fix_status present=%v", served["id"], present)
		}
	}
}
