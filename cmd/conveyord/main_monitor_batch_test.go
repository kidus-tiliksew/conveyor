package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The reports of one test run on the base branch.
const (
	passedBaseRun   = `{"action":"completed","check_run":{"id":7,"head_sha":"landed","status":"completed","conclusion":"success","check_suite":{"head_branch":"main"},"pull_requests":[]},"repository":{"full_name":"acme/app"}}`
	passedBaseSuite = `{"action":"completed","check_suite":{"head_sha":"landed","head_branch":"main","status":"completed","conclusion":"success","pull_requests":[]},"repository":{"full_name":"acme/app"}}`
	failedBaseSuite = `{"action":"completed","check_suite":{"head_sha":"landed","head_branch":"main","status":"completed","conclusion":"timed_out","pull_requests":[]},"repository":{"full_name":"acme/app"}}`
	baseStatus      = `{"sha":"landed","state":"success","context":"ci","branches":[{"name":"main"}],"repository":{"full_name":"acme/app"}}`
	passedRunRecord = `[{"check_runs":[{"id":8,"name":"ci","html_url":"https://github.com/acme/app/runs/8","status":"completed","conclusion":"success","run_attempt":2}]}]`
)

// reportWatch orders the steps of shared check reads: the clock moves only when
// the test moves it, and each step of a report and of an owner is awaited.
type reportWatch struct {
	monitorClock
	t       *testing.T
	polls   *monitorPoller
	applier *githubtrigger.WebhookApplier
	armed   chan time.Duration
	joined  chan struct{}
	idle    chan struct{}
}

func watchReports(t *testing.T, polls *monitorPoller, applier *githubtrigger.WebhookApplier) *reportWatch {
	t.Helper()
	w := &reportWatch{t: t, polls: polls, applier: applier, armed: make(chan time.Duration, 256), joined: make(chan struct{}, 256), idle: make(chan struct{}, 256)}
	w.now = time.Now().UTC()
	polls.Now, polls.Timer = w.Now, w.Timer
	polls.checkReads.stepped = func(step string) {
		switch step {
		case "joined":
			w.joined <- struct{}{}
		case "idle":
			w.idle <- struct{}{}
		}
	}
	return w
}

func (w *reportWatch) Timer(wait time.Duration) (<-chan time.Time, func()) {
	fired, stop := w.monitorClock.Timer(wait)
	w.armed <- wait
	return fired, stop
}

// submit hands one report to the applier and returns once it waits for a read.
func (w *reportWatch) submit(id, event, body string) {
	w.t.Helper()
	w.applier.Submit(githubtrigger.WebhookDelivery{Workspace: "demo", ID: id, Event: event, Body: []byte(body), ReceivedAt: w.Now()})
	received(w.t, "the joining of report "+id, w.joined)
}

// open submits the first report of a group and returns once its timer runs.
func (w *reportWatch) open(id, event, body string) {
	w.t.Helper()
	w.submit(id, event, body)
	if wait := received(w.t, "the timer of report "+id, w.armed); wait != checkReadWait {
		w.t.Fatalf("report %s waits %s, want %s", id, wait, checkReadWait)
	}
}

// settled waits for the timer of a report that opened a group. A report that
// wrongly shares a group arms none, and the count of the reads then says so.
func (w *reportWatch) settled() {
	select {
	case <-w.armed:
	case <-time.After(lifecycleLimit):
	}
}

// fire moves the clock to the end of the wait and requires that a timer fires.
func (w *reportWatch) fire(wait time.Duration) {
	w.t.Helper()
	if fired := w.Advance(wait); fired != 1 {
		w.t.Fatalf("%d timers fired after %s, want one", fired, wait)
	}
}

// answered returns once every submitted delivery has ended.
func (w *reportWatch) answered() {
	w.t.Helper()
	done := make(chan struct{})
	go func() { w.applier.Wait(); close(done) }()
	received(w.t, "the end of every delivery", done)
}

// drained requires that nothing stays behind the last answered report: no
// waiting group, no running timer, and no owner.
func (w *reportWatch) drained() {
	w.t.Helper()
	w.answered()
	w.polls.checkReads.owners.Wait()
	w.polls.checkReads.mu.Lock()
	keys := len(w.polls.checkReads.pending)
	w.polls.checkReads.mu.Unlock()
	if timers := w.running(); keys != 0 || timers != 0 || len(w.polls.checkReads.slots) != 0 {
		w.t.Fatalf("after the last report: %d owned keys, %d running timers, %d taken slots", keys, timers, len(w.polls.checkReads.slots))
	}
}

// running counts the timers that neither fired nor stopped.
func (w *reportWatch) running() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	count := 0
	for _, timer := range w.timers {
		if !timer.done && !timer.stopped {
			count++
		}
	}
	return count
}

// historyForge is a base branch with one direct push on top of merged tasks,
// each of which brought in a chain of side commits. It answers and records every
// request of a monitor read.
type historyForge struct {
	t       *testing.T
	pages   []string
	compare []string
	pulls   map[string]string
	details map[string]string
	total   int

	mu       sync.Mutex
	requests []string
	checks   map[string]string
}

// replayedChains is the history that the request counts are stated for: 61
// merges with 278 side commits and one direct push make 340 commits, the size
// of one day on the main branch of this repository.
func replayedChains() []int {
	return append(slices.Repeat([]int{5}, 34), slices.Repeat([]int{4}, 27)...)
}

// useHistory replaces the scripted repository of f with a history of one merged
// task for each chain, all of them recorded by Conveyor.
func useHistory(f *postMergeFixture, chains []int) *historyForge {
	f.t.Helper()
	h := &historyForge{t: f.t, pulls: map[string]string{}, details: map[string]string{}, checks: map[string]string{}}
	at := time.Now().UTC().Format(time.RFC3339)
	var oldest []string
	commit := func(sha, message string, parents ...string) {
		named := make([]map[string]string, 0, len(parents))
		for _, parent := range parents {
			named = append(named, map[string]string{"sha": parent})
		}
		body, err := json.Marshal(map[string]any{"sha": sha, "html_url": "https://github.com/acme/app/commit/" + sha, "parents": named,
			"commit": map[string]any{"message": message, "committer": map[string]string{"date": at}}})
		if err != nil {
			f.t.Fatal(err)
		}
		oldest = append(oldest, string(body))
	}
	tip := "before"
	for i, chain := range chains {
		id, landed, side := fmt.Sprintf("task-%d", i), fmt.Sprintf("landed-%d", i), tip
		pull := fmt.Sprintf(`{"number":%d,"html_url":"https://github.com/acme/app/pull/%d","merged_at":%q,"merged_by":{"login":"operator"},"merge_commit_sha":%q,"head":{"ref":"conveyor/%s","sha":"side-%d-%d"}}`, 100+i, 100+i, at, landed, id, i, chain-1)
		for j := range chain {
			sha := fmt.Sprintf("side-%d-%d", i, j)
			commit(sha, "work", side)
			h.pulls[sha], side = "["+pull+"]", sha
		}
		commit(landed, "Merge "+id, tip, side)
		h.pulls[landed], h.details[strconv.Itoa(100+i)], tip = "["+pull+"]", pull, landed
		if err := f.st.CreateTask(f.ctx, core.Task{ID: id, Workspace: "demo", Repo: "app", BaseBranch: "main", Branch: "conveyor/" + id, State: core.TaskMerged, CreatedAt: time.Now().UTC()}); err != nil {
			f.t.Fatal(err)
		}
		for _, event := range []core.Event{
			{TaskID: id, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 100 + i, "head_sha": side})},
			{TaskID: id, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "pull_request": 100 + i, "head_sha": side, "merge_commit_sha": landed})},
		} {
			if err := f.st.AppendEvent(f.ctx, event); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	commit("pushed", "typed on main", tip)
	h.total = len(oldest)
	newest := slices.Clone(oldest)
	slices.Reverse(newest)
	page := func(commits []string) []string {
		var pages []string
		for chunk := range slices.Chunk(commits, 100) {
			pages = append(pages, strings.Join(chunk, ","))
		}
		return pages
	}
	h.pages, h.compare = page(newest), page(oldest)
	f.polls.Runner = func(context.Context, string, string) (func(context.Context, ...string) ([]byte, error), error) {
		return h.run, nil
	}
	var filed atomic.Int32
	f.polls.Service.Intake = func(ctx context.Context, request monitor.TaskRequest) (monitor.IntakeResult, error) {
		f.intakes.Add(1)
		task := core.Task{ID: fmt.Sprintf("filed-%d", filed.Add(1)), Workspace: "demo", Repo: request.Repository, Source: request.Source, IntakeKey: request.IntakeKey, Body: request.Body, State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}
		return monitor.IntakeResult{Task: task, Created: true}, f.st.CreateTask(ctx, task)
	}
	return h
}

func (h *historyForge) run(_ context.Context, args ...string) ([]byte, error) {
	request := strings.Join(args[3:], " ")
	h.mu.Lock()
	h.requests = append(h.requests, request)
	h.mu.Unlock()
	path := strings.TrimPrefix(args[3], "repos/acme/app/")
	number := 1
	if _, page, paged := strings.Cut(request, "page=100 -f page="); paged {
		number, _ = strconv.Atoi(strings.Fields(page)[0])
	}
	at := func(pages []string) string {
		if number > len(pages) {
			return ""
		}
		return pages[number-1]
	}
	switch commit, rest, _ := strings.Cut(strings.TrimPrefix(path, "commits/"), "/"); {
	case path == "commits/main":
		return []byte(`{"sha":"pushed"}`), nil
	case path == "commits":
		return []byte("[" + at(h.pages) + "]"), nil
	case path == "compare/before...main":
		return []byte(fmt.Sprintf(`{"status":"ahead","total_commits":%d,"commits":[%s]}`, h.total, at(h.compare))), nil
	case strings.HasPrefix(path, "compare/") && strings.HasSuffix(path, "...pushed"):
		return []byte(`{"files":[{"filename":"internal/pushed.go"}]}`), nil
	case strings.HasPrefix(path, "pulls/"):
		return []byte(h.details[strings.TrimPrefix(path, "pulls/")]), nil
	case strings.HasPrefix(path, "contents/"):
		return nil, errors.New("HTTP 404: not found")
	case rest == "pulls":
		if pulls := h.pulls[commit]; pulls != "" {
			return []byte(pulls), nil
		}
		return []byte(`[]`), nil
	case rest == "check-runs":
		h.mu.Lock()
		defer h.mu.Unlock()
		if checks := h.checks[commit]; checks != "" {
			return []byte(checks), nil
		}
		return []byte(passedRunRecord), nil
	}
	return nil, fmt.Errorf("unscripted request: %s", request)
}

func (h *historyForge) setChecks(commit, checks string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checks[commit] = checks
}

// take returns the requests since the last call, sorted into what they read.
func (h *historyForge) take() (count int, kinds map[string]int, requests []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	requests, h.requests = h.requests, nil
	kinds = map[string]int{}
	for _, request := range requests {
		path, _, _ := strings.Cut(strings.TrimPrefix(request, "repos/acme/app/"), " ")
		switch {
		case path == "commits/main":
			kinds["head"]++
		case path == "commits":
			kinds["list"]++
		case path == "compare/before...main":
			kinds["comparison"]++
		case strings.HasPrefix(path, "compare/"):
			kinds["files"]++
		case strings.HasPrefix(path, "pulls/"):
			kinds["pull detail"]++
		case strings.HasPrefix(path, "contents/"):
			kinds["hints"]++
		case strings.HasSuffix(path, "/pulls"):
			kinds["pulls"]++
		case strings.HasSuffix(path, "/check-runs"):
			kinds["checks"]++
		}
	}
	return len(requests), kinds, requests
}

func requireCounts(t *testing.T, what string, got, want map[string]int) {
	t.Helper()
	total := 0
	for _, count := range got {
		total += count
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: %d requests %v, want %v", what, total, got, want)
	}
}

var (
	coldReadRequests   = map[string]int{"head": 1, "list": 4, "pulls": 1, "hints": 62, "checks": 61, "files": 1}
	repeatReadRequests = map[string]int{"comparison": 4, "pulls": 1, "hints": 62, "checks": 61, "files": 1}
)

const (
	coldReadCost   = 130
	repeatReadCost = 129
)

// newReplay is the replayed history after the read of its last push.
func newReplay(t *testing.T) (*postMergeFixture, *historyForge, *reportWatch) {
	t.Helper()
	f := newPostMergeFixture(t)
	h := useHistory(f, replayedChains())
	w := watchReports(t, f.polls, f.applier)
	f.deliver("push", "push", basePushBody)
	if count, kinds, _ := h.take(); count != coldReadCost {
		t.Fatalf("the push's read made %d requests, want %d: %v", count, coldReadCost, kinds)
	}
	return f, h, w
}

// One read of the replayed history costs 130 requests at first and 129 after
// that. It still reads each merge's checks and the hints of each commit at that
// commit, so a check that failed since the last read is filed.
func TestRecordedBudget(t *testing.T) {
	f := newPostMergeFixture(t)
	h := useHistory(f, replayedChains())
	f.deliver("push", "push", basePushBody)
	count, kinds, _ := h.take()
	requireCounts(t, "first read", kinds, coldReadRequests)
	if count != coldReadCost || h.total != 340 {
		t.Errorf("first read of %d commits made %d requests, want %d", h.total, count, coldReadCost)
	}
	filed := f.intakes.Load()
	h.setChecks("landed-17", failedRunRecord)
	f.deliver("push again", "push", basePushBody)
	count, kinds, requests := h.take()
	requireCounts(t, "repeated read", kinds, repeatReadRequests)
	if count != repeatReadCost {
		t.Errorf("the repeated read made %d requests, want %d", count, repeatReadCost)
	}
	if f.intakes.Load() != filed+1 {
		t.Fatalf("the check that failed since the first read filed %d tasks, want one", f.intakes.Load()-filed)
	}
	for _, commit := range []string{"pushed", "landed-0", "landed-60"} {
		if !slices.ContainsFunc(requests, func(request string) bool {
			return strings.Contains(request, "/contents/") && strings.Contains(request, " ref="+commit)
		}) {
			t.Fatalf("the hints of %s were not read at that commit", commit)
		}
	}
	t.Logf("requests: first read %d, each later read %d, commits %d", coldReadCost, repeatReadCost, h.total)
}

// One CI run reports 15 checks and then their suite. All 16 reports wait for one
// read, which starts four minutes after the first, and a status joins them. When
// the eighth check fails, its report starts a read at once, and the reports after
// it share a second one. A report that comes after the last read started causes
// one more read, and no other.
func TestReportBurst(t *testing.T) {
	for _, test := range []struct {
		name    string
		failed  int
		status  bool
		reports int
		cost    int
	}{
		{name: "every check passes", failed: -1, reports: 16, cost: 129},
		{name: "the eighth check fails", failed: 7, reports: 16, cost: 258},
		{name: "with a status", failed: -1, status: true, reports: 17, cost: 129},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, h, w := newReplay(t)
			ended := make(chan struct{}, 64)
			apply := f.applier.Handlers.ChecksMonitor
			f.applier.Handlers.ChecksMonitor = func(ctx context.Context, repository, sha string, branches []string) error {
				defer func() { ended <- struct{}{} }()
				return apply(ctx, repository, sha, branches)
			}
			sent, answered, early, waiting := 0, 0, 0, false
			submit := func(event, body string) {
				sent++
				f.applier.Submit(githubtrigger.WebhookDelivery{Workspace: "demo", ID: fmt.Sprintf("report-%d", sent), Event: event, Body: []byte(body)})
			}
			// Every report joins a group before it can end, so a sender waits for
			// that alone. The results are collected only here, each of them once.
			joined := func() {
				t.Helper()
				received(t, fmt.Sprintf("the joining of report %d", sent), w.joined)
			}
			results := func() {
				t.Helper()
				for ; answered < sent; answered++ {
					received(t, fmt.Sprintf("result %d of %d reports", answered+1, sent), ended)
				}
			}
			send := func(event, body string) {
				t.Helper()
				submit(event, body)
				joined()
				if !waiting {
					// The clock must not move before the group's timer runs.
					received(t, "the timer of a group", w.armed)
					waiting = true
				}
			}
			suite := passedBaseSuite
			for i := range 15 {
				if i != test.failed {
					send("check_run", passedBaseRun)
					continue
				}
				// The early read can end before the sender goes on. The test
				// always takes that order: the read ends first, and only then
				// are the join and the results collected.
				submit("check_run", baseCheckRun)
				received(t, "the end of the early read", w.idle)
				joined()
				results()
				waiting = false
				var kinds map[string]int
				early, kinds, _ = h.take()
				requireCounts(t, "the early read", kinds, repeatReadRequests)
				suite = strings.Replace(passedBaseSuite, `"success"`, `"failure"`, 1)
			}
			send("check_suite", suite)
			if test.status {
				send("status", baseStatus)
			}
			if sent != test.reports {
				t.Fatalf("sent %d reports, want %d", sent, test.reports)
			}
			w.Advance(checkReadWait - time.Second)
			if count, kinds, _ := h.take(); count != 0 {
				t.Fatalf("%d reports made %d reads with %d requests before the wait was over, want one read after it", sent, kinds["comparison"]/4, count)
			}
			w.fire(time.Second)
			w.drained()
			results()
			count, kinds, _ := h.take()
			requireCounts(t, "the shared read", kinds, repeatReadRequests)
			if early+count != test.cost {
				t.Fatalf("%d reports made %d requests, want %d", sent, early+count, test.cost)
			}
			t.Logf("requests: %d reports of one CI run, %s: %d", sent, test.name, early+count)

			w.open("late", "check_run", passedBaseRun)
			w.fire(checkReadWait)
			w.drained()
			sent++
			results()
			if late, _, _ := h.take(); late != repeatReadCost {
				t.Fatalf("a report across the cut made %d requests, want %d", late, repeatReadCost)
			}
			if len(w.joined) != 0 || len(w.armed) != 0 || len(ended) != 0 {
				t.Fatalf("signals left behind: %d joined, %d timers, %d results", len(w.joined), len(w.armed), len(ended))
			}
			if f.lines.Load() != 0 {
				t.Fatalf("%d error lines", f.lines.Load())
			}
		})
	}
}

// A report every minute for an hour starts 15 reads. When each wait is followed
// by a failed check, an hour starts 30 reads, which is the most that one server
// does for one repository. After the last report nothing runs.
func TestReportCadence(t *testing.T) {
	_, h, w := newReplay(t)
	reads := func(what string, want int) {
		t.Helper()
		count, kinds, _ := h.take()
		if starts := kinds["comparison"] / 4; starts != want || count != want*repeatReadCost {
			t.Fatalf("%s: %d reads with %d requests, want %d with %d", what, starts, count, want, want*repeatReadCost)
		}
		t.Logf("requests: %s %d in %d reads", what, count, want)
	}
	waiting := false
	for minute := range 60 {
		id := fmt.Sprintf("minute-%d", minute)
		if waiting {
			w.submit(id, "check_run", passedBaseRun)
		} else {
			w.open(id, "check_run", passedBaseRun)
			waiting = true
		}
		if w.Advance(time.Minute) > 0 {
			w.drained()
			waiting = false
		}
	}
	reads("an hour of reports", 15)

	start := w.Now()
	for w.Now().Sub(start) < time.Hour {
		w.submit("failed", "check_run", baseCheckRun)
		w.drained()
		w.open("passed", "check_run", passedBaseRun)
		w.fire(checkReadWait)
		w.drained()
	}
	reads("an hour of reports with failures", 30)
	// The owner has reported its end, so its goroutine only has to return.
	for limit := time.Now().Add(lifecycleLimit); stackCount(").ownCheckReads(") != 0; runtime.Gosched() {
		if time.Now().After(limit) {
			t.Fatal("an owner still runs after the last report")
		}
	}
}

// A report that arrives while a read runs waits for the next read. That read
// may have passed the report's commit already, so its answer is not enough: the
// failure here appears after the first read got its check runs.
func TestReportDuringRead(t *testing.T) {
	f := newPostMergeFixture(t)
	w := watchReports(t, f.polls, f.applier)
	var checkReads atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	hold := func(request string) {
		if strings.Contains(request, "/check-runs") && checkReads.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	f.answered.Store(&hold)
	w.open("first", "check_run", passedBaseRun)
	w.fire(checkReadWait)
	received(t, "the first check read", entered)
	w.submit("last", "check_run", passedBaseRun)
	f.checks.Store(failedRunRecord)
	close(release)
	if f.postMergeObservations() != 0 {
		t.Fatal("the first read saw the later failure")
	}
	select {
	case <-w.armed:
		if checkReads.Load() != 1 {
			t.Fatalf("%d check reads before the second wait ended", checkReads.Load())
		}
		w.fire(checkReadWait)
	case <-w.idle:
		// No report waits for a second read. The counts below say so.
	case <-time.After(lifecycleLimit):
		t.Fatal("the first read did not end")
	}
	w.drained()
	if checkReads.Load() != 2 || f.postMergeObservations() != 1 || f.intakes.Load() != 1 {
		t.Fatalf("check reads=%d observations=%d tasks=%d, want the failure filed by a second read", checkReads.Load(), f.postMergeObservations(), f.intakes.Load())
	}
}

// A report that arrives in the moment in which an owner gives up its key gets
// an owner of its own.
func TestReportHandoff(t *testing.T) {
	f := newPostMergeFixture(t)
	w := watchReports(t, f.polls, f.applier)
	stepped := w.polls.checkReads.stepped
	var once sync.Once
	w.polls.checkReads.stepped = func(step string) {
		stepped(step)
		if step == "idle" {
			once.Do(func() {
				w.applier.Submit(githubtrigger.WebhookDelivery{Workspace: "demo", ID: "between", Event: "check_run", Body: []byte(passedBaseRun)})
				select {
				case <-w.joined:
				case <-time.After(lifecycleLimit):
					t.Error("the report between two owners did not join")
				}
			})
		}
	}
	w.open("first", "check_run", passedBaseRun)
	w.fire(checkReadWait)
	received(t, "the end of the first owner", w.idle)
	received(t, "the timer of the report between two owners", w.armed)
	reads := f.reads.Load()
	w.fire(checkReadWait)
	w.drained()
	if reads == 0 || f.reads.Load() <= reads {
		t.Fatalf("requests=%d then %d, want a read for each report", reads, f.reads.Load())
	}
}

// Merge readiness starts at once and keeps its own retry while the monitor
// waits, also for a ninth report, when more reports wait than the applier has
// slots.
func TestReportMergeNow(t *testing.T) {
	f := newRetryFixture(t)
	f.seedApprovedTask()
	w := watchReports(t, f.polls, f.applier)
	ready := make(chan string, 64)
	readiness := f.applier.Handlers.Checks
	f.applier.Handlers.Checks = func(ctx context.Context, repository, sha string, branches []string) error {
		err := readiness(ctx, repository, sha, branches)
		if err == nil {
			ready <- sha
		}
		return err
	}
	w.open("run-0", "check_run", passedBaseRun)
	received(t, "the readiness of the first report", ready)
	for i := 1; i < 8; i++ {
		w.submit(fmt.Sprintf("run-%d", i), "check_run", passedBaseRun)
		received(t, "the readiness of a waiting report", ready)
	}
	f.failView.Store(true)
	// This suite belongs to the base branch and to the task's branch, so both
	// halves have work.
	w.applier.Submit(githubtrigger.WebhookDelivery{Workspace: "demo", ID: "ninth", Event: "check_suite", Body: []byte(`{"action":"completed","check_suite":{"head_sha":"head-b","head_branch":"main","conclusion":"success","pull_requests":[{"head":{"ref":"conveyor/task-b"}}]},"repository":{"full_name":"acme/app"}}`)})
	if sha := received(t, "the merge of the ninth report", ready); sha != "head-b" {
		t.Fatalf("readiness of %s, want the ninth report", sha)
	}
	received(t, "the joining of the ninth report", w.joined)
	f.mu.Lock()
	merges, views, runners := f.merges, f.views, f.runnerCalls
	f.mu.Unlock()
	if f.taskState("task-b") != core.TaskMerged || merges != 1 || views < 2 || runners != 0 || w.running() != 1 {
		t.Fatalf("during the wait: state=%s merges=%d views=%d monitor reads=%d timers=%d, want a merge after a retry and no read", f.taskState("task-b"), merges, views, runners, w.running())
	}
	w.fire(checkReadWait)
	w.drained()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runnerCalls != 1 || f.merges != 1 {
		t.Fatalf("after the wait: monitor reads=%d merges=%d, want one of each", f.runnerCalls, f.merges)
	}
}

// A shared read that fails is retried once for the whole group, and every
// report of the group gets the result.
func TestReportRetry(t *testing.T) {
	f := newPostMergeFixture(t)
	w := watchReports(t, f.polls, f.applier)
	f.checks.Store(failedRunRecord)
	w.open("one", "check_run", passedBaseRun)
	w.submit("two", "check_run", passedBaseRun)
	f.failNext.Store(3)
	w.fire(checkReadWait)
	w.drained()
	if f.failNext.Load() != 0 || f.postMergeObservations() != 1 || f.intakes.Load() != 1 || f.lines.Load() != 0 {
		t.Fatalf("failures left=%d observations=%d tasks=%d error lines=%d, want the failure filed by the retry", f.failNext.Load(), f.postMergeObservations(), f.intakes.Load(), f.lines.Load())
	}
}

// receiverOf is the signed receiver of one server on the store of f. It answers
// with the status of the delivery.
func receiverOf(t *testing.T, st store.Backend, applier *githubtrigger.WebhookApplier) func(id, event, body string) int {
	t.Helper()
	server := httpapi.NewServer(st)
	server.GitHubWebhookApplier = applier
	handler := server.Handler()
	return func(id, event, body string) int { return postReport(handler, "demo", id, event, body) }
}

func postReport(handler http.Handler, workspace, id, event, body string) int {
	mac := hmac.New(sha256.New, []byte(replaySecret))
	mac.Write([]byte(body))
	req := httptest.NewRequest(http.MethodPost, "/v1/github/webhook/"+workspace, strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-GitHub-Event", event)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Code
}

// connectApp gives the workspace of f an App with the webhook secret of the
// signed deliveries.
func connectApp(f *postMergeFixture) {
	f.t.Helper()
	backend, ok := f.st.(interface {
		ConfigureGitHubAppKeyEncryptionKey([]byte)
	})
	if !ok {
		f.t.Fatal("the store takes no App key")
	}
	backend.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		f.t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 41, AppSlug: "conveyor-demo", ClientID: "client"}, PrivateKey: private, WebhookSecret: replaySecret}
	if _, err = f.st.StoreWorkspaceGitHubApp(f.ctx, "demo", app); err != nil {
		f.t.Fatal(err)
	}
}

// A rate limit that outlasts every retry costs a group nine requests, however
// many reports it holds. Each report is then logged and forgotten once, so
// GitHub can send each of them again.
func TestReportLimited(t *testing.T) {
	f := newPostMergeFixture(t)
	connectApp(f)
	f.checks.Store(failedRunRecord)
	scripted := f.polls.Runner
	var limited atomic.Bool
	var refused atomic.Int32
	f.polls.Runner = func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error) {
		run, err := scripted(ctx, workspace, slug)
		return func(ctx context.Context, args ...string) ([]byte, error) {
			if limited.Load() {
				refused.Add(1)
				return nil, githubtrigger.RateLimitedError(time.Now().Add(20*time.Minute), errors.New("GitHub REST status 403: API rate limit exceeded"))
			}
			return run(ctx, args...)
		}, err
	}
	var mu sync.Mutex
	var lines, forgotten []string
	f.applier.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	forget := f.applier.Forget
	f.applier.Forget = func(ctx context.Context, workspace, id string) error {
		mu.Lock()
		forgotten = append(forgotten, id)
		mu.Unlock()
		return forget(ctx, workspace, id)
	}
	w := watchReports(t, f.polls, f.applier)
	post := receiverOf(t, f.st, f.applier)
	ids := []string{"one", "two", "three"}
	send := func() {
		t.Helper()
		for i, id := range ids {
			if code := post(id, "check_run", passedBaseRun); code != http.StatusAccepted {
				t.Fatalf("report %s: status %d", id, code)
			}
			received(t, "the joining of report "+id, w.joined)
			if i == 0 {
				received(t, "the timer of the group", w.armed)
			}
		}
	}
	limited.Store(true)
	send()
	w.fire(checkReadWait)
	w.drained()
	if refused.Load() != 9 {
		t.Fatalf("%d refused requests, want nine for the whole group", refused.Load())
	}
	slices.Sort(forgotten)
	if want := []string{"one", "three", "two"}; !slices.Equal(forgotten, want) || len(lines) != 3 {
		t.Fatalf("forgotten=%v lines=%v, want each report once", forgotten, lines)
	}
	for _, id := range ids {
		if count := strings.Count(strings.Join(lines, "\n"), "delivery="+id+" "); count != 1 {
			t.Fatalf("report %s is named in %d lines: %v", id, count, lines)
		}
	}
	limited.Store(false)
	send()
	w.fire(checkReadWait)
	w.drained()
	if f.postMergeObservations() != 1 || f.intakes.Load() != 1 || len(forgotten) != 3 {
		t.Fatalf("redelivery: observations=%d tasks=%d forgotten=%v", f.postMergeObservations(), f.intakes.Load(), forgotten)
	}
}

// A server that stops drops the waiting reports without a read. The next start
// reads the monitored repositories although webhooks arrive, and finds the
// failed check.
func TestReportRestart(t *testing.T) {
	f := newPostMergeFixture(t)
	connectApp(f)
	f.deliver("push", "push", basePushBody)
	f.checks.Store(failedRunRecord)
	serving, stop := context.WithCancel(f.ctx)
	defer stop()
	applier := newGitHubWebhookApplier(f.st, f.polls.Dispatcher, f.polls.PushedRef, f.polls.ChecksCompleted, nil, func(string) {}, t.Logf)
	applier.Start(serving)
	w := watchReports(t, f.polls, applier)
	reads := f.reads.Load()
	post := receiverOf(t, f.st, applier)
	if code := post("waiting", "check_run", passedBaseRun); code != http.StatusAccepted {
		t.Fatalf("status %d", code)
	}
	received(t, "the joining of the report", w.joined)
	received(t, "the timer of the report", w.armed)
	stop()
	w.drained()
	if f.reads.Load() != reads || f.postMergeObservations() != 0 {
		t.Fatalf("the stopped server made %d requests and %d observations", f.reads.Load()-reads, f.postMergeObservations())
	}
	if code := post("waiting", "check_run", passedBaseRun); code != http.StatusOK {
		t.Fatalf("the dropped report sent again: status %d, want 200 for a recorded one", code)
	}

	restarted := &monitorPoller{Store: f.st, Dispatcher: dispatch.New(f.st, f.cfg, nil), Service: f.polls.Service, Config: f.polls.Config, Runner: f.polls.Runner, Sleep: f.polls.Sleep}
	fallback := newGitHubFallback(f.st, restarted.Dispatcher, func(context.Context) ([]string, error) { return []string{"demo"}, nil }, restarted, t.Logf)
	started := make(chan struct{}, 16)
	fallback.Stepped = func(_, event string, _ bool, _ time.Time) {
		if event == "start" {
			started <- struct{}{}
		}
	}
	next, end := context.WithCancel(f.ctx)
	t.Cleanup(func() { end(); fallback.Wait() })
	fallback.Start(next, []string{"demo"})
	received(t, "the start-up read", started)
	if f.postMergeObservations() != 1 || f.intakes.Load() != 1 {
		t.Fatalf("after the restart: observations=%d tasks=%d, want the failed check filed", f.postMergeObservations(), f.intakes.Load())
	}
}

// Two servers share a database. Each report runs on the server that recorded
// it, so each server reads for its own reports, a report that comes twice runs
// once, and both reads file one task.
func TestReportPeers(t *testing.T) {
	f := newPostMergeFixture(t)
	connectApp(f)
	f.checks.Store(failedRunRecord)
	type peer struct {
		*reportWatch
		post  func(id, event, body string) int
		reads *atomic.Int32
	}
	peers := make([]peer, 2)
	for i := range peers {
		reads := &atomic.Int32{}
		polls := &monitorPoller{Store: f.st, Dispatcher: f.polls.Dispatcher, Service: f.polls.Service, Config: f.polls.Config, Sleep: f.polls.Sleep,
			Runner: func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error) {
				reads.Add(1)
				return f.polls.Runner(ctx, workspace, slug)
			}}
		applier := newGitHubWebhookApplier(f.st, polls.Dispatcher, polls.PushedRef, polls.ChecksCompleted, nil, func(string) {}, t.Logf)
		applier.Start(t.Context())
		peers[i] = peer{watchReports(t, polls, applier), receiverOf(t, f.st, applier), reads}
	}
	for i, p := range peers {
		if code := p.post(fmt.Sprintf("report-%d", i), "check_run", passedBaseRun); code != http.StatusAccepted {
			t.Fatalf("server %d: status %d", i, code)
		}
		received(t, "the joining on each server", p.joined)
		p.settled()
	}
	if code := peers[1].post("report-0", "check_run", passedBaseRun); code != http.StatusOK {
		t.Fatalf("the same report on the other server: status %d, want 200 for a recorded one", code)
	}
	for i, p := range peers {
		p.Advance(checkReadWait)
		p.drained()
		if p.reads.Load() != 1 {
			t.Fatalf("server %d read %d times, want once", i, p.reads.Load())
		}
	}
	if f.postMergeObservations() != 1 || f.intakes.Load() != 1 {
		t.Fatalf("observations=%d tasks=%d, want one of each", f.postMergeObservations(), f.intakes.Load())
	}
}

// quietReports is one server whose monitored repositories have no new commits.
// reads names each read as it starts, and hold can keep one from ending.
type quietReports struct {
	*reportWatch
	ctx   context.Context
	reads chan string
	hold  func(read string)
}

func newQuietReports(t *testing.T, current func(workspace string) *config.Config) *quietReports {
	t.Helper()
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	q := &quietReports{ctx: store.WithActor(t.Context(), store.SystemActor()), reads: make(chan string, 64), hold: func(string) {}}
	settings := func(ctx context.Context) (*config.Config, error) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		return current(workspace), nil
	}
	polls := &monitorPoller{Store: st, Dispatcher: dispatch.New(st, current("demo"), nil), Service: &monitor.Service{Store: st, Enabled: true}, Config: settings,
		Runner: func(_ context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error) {
			q.reads <- workspace + " " + slug
			q.hold(workspace + " " + slug)
			return func(_ context.Context, args ...string) ([]byte, error) { return quietMonitorRead(args...), nil }, nil
		},
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
	applier := newGitHubWebhookApplier(st, &recordingChecksDispatcher{}, polls.PushedRef, polls.ChecksCompleted, nil, func(string) {}, t.Logf)
	// Merge readiness has no part in these tests.
	applier.Handlers.Checks = nil
	applier.Start(q.ctx)
	q.reportWatch = watchReports(t, polls, applier)
	return q
}

func (q *quietReports) report(workspace, repository, branch string) {
	q.t.Helper()
	body := strings.NewReplacer("acme/app", repository, `"main"`, strconv.Quote(branch)).Replace(passedBaseRun)
	q.applier.Submit(githubtrigger.WebhookDelivery{Workspace: workspace, ID: workspace + repository + branch, Event: "check_run", Body: []byte(body)})
	received(q.t, "the joining of a report of "+workspace+" "+repository, q.joined)
	q.settled()
}

// taken returns the names of the reads that started, in order of name.
func (q *quietReports) taken() []string {
	names := []string{}
	for len(q.reads) > 0 {
		names = append(names, <-q.reads)
	}
	slices.Sort(names)
	return names
}

func monitoredSettings(workspace string, repositories ...config.Repo) *config.Config {
	cfg := &config.Config{Workspace: workspace, Repos: repositories}
	cfg.Monitor = config.MonitorConfig{Enabled: true, PollInterval: time.Minute, StartupWindow: time.Hour}
	for _, repository := range repositories {
		cfg.Monitor.Repositories = append(cfg.Monitor.Repositories, repository.Name)
	}
	return cfg
}

// Two workspaces that monitor the same repository read it with their own App.
func TestReportWorkspaces(t *testing.T) {
	q := newQuietReports(t, func(workspace string) *config.Config {
		return monitoredSettings(workspace, config.Repo{Name: "app", GitHub: "acme/app", Base: "main"})
	})
	q.report("demo", "acme/app", "main")
	q.report("other", "acme/app", "main")
	q.Advance(checkReadWait)
	q.drained()
	if got, want := q.taken(), []string{"demo acme/app", "other acme/app"}; !slices.Equal(got, want) {
		t.Fatalf("reads=%v want %v", got, want)
	}
}

// A repository whose read takes long does not delay the read of another one.
func TestReportRepos(t *testing.T) {
	settings := monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/app", Base: "main"}, config.Repo{Name: "web", GitHub: "acme/web", Base: "main"})
	q := newQuietReports(t, func(string) *config.Config { return settings })
	release := make(chan struct{})
	q.hold = func(read string) {
		if read == "demo acme/app" {
			<-release
		}
	}
	end := sync.OnceFunc(func() { close(release) })
	defer end()
	q.report("demo", "acme/app", "main")
	q.fire(checkReadWait)
	if read := received(t, "the first repository's read", q.reads); read != "demo acme/app" {
		t.Fatalf("read %s", read)
	}
	q.report("demo", "acme/web", "main")
	q.Advance(checkReadWait)
	if read := received(t, "the second repository's read during the first", q.reads); read != "demo acme/web" {
		t.Fatalf("read %s", read)
	}
	end()
	q.drained()
}

// The settings that count are those at the end of the wait. A monitor that was
// turned off, or whose base branch or repository changed during the wait, makes
// no request. That includes a repository that is now configured under another
// name: only a new report reads it, and under that name.
func TestReportSettings(t *testing.T) {
	original := monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/app", Base: "main"})
	off := monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/app", Base: "main"})
	off.Monitor.Enabled = false
	for _, test := range []struct {
		name  string
		after *config.Config
		reads []string
		// fresh is the configured name under which a new report then reads.
		fresh string
	}{
		{"unchanged", original, []string{"demo acme/app"}, ""},
		{"turned off", off, []string{}, ""},
		{"another base branch", monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/app", Base: "release"}), []string{}, ""},
		{"another repository", monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/moved", Base: "main"}), []string{}, ""},
		{"another configured name", monitoredSettings("demo", config.Repo{Name: "renamed", GitHub: "acme/app", Base: "main"}), []string{}, "renamed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var current atomic.Pointer[config.Config]
			current.Store(original)
			q := newQuietReports(t, func(string) *config.Config { return current.Load() })
			q.report("demo", "acme/app", "main")
			current.Store(test.after)
			q.fire(checkReadWait)
			q.drained()
			if got := q.taken(); !slices.Equal(got, test.reads) {
				t.Fatalf("reads=%v want %v", got, test.reads)
			}
			if test.fresh == "" {
				return
			}
			q.report("demo", "acme/app", "main")
			q.fire(checkReadWait)
			q.drained()
			if got, want := q.taken(), []string{"demo acme/app"}; !slices.Equal(got, want) {
				t.Fatalf("reads of a new report=%v want %v", got, want)
			}
			for name, want := range map[string]string{"app": "", test.fresh: "quiet-head"} {
				if tip, err := q.polls.Store.MonitorTip(store.WithWorkspace(q.ctx, "demo"), name); err != nil || tip != want {
					t.Fatalf("the read position of %s is %q, err=%v, want %q", name, tip, err, want)
				}
			}
		})
	}
}

// A report that waits into an archive reads nothing, also when the workspace is
// restored before the wait ends. A report after the restore reads, and does not
// join the old group.
func TestReportArchive(t *testing.T) {
	g := newGateRig(t, gateHead)
	g.awaitRunning()
	w := watchReports(t, g.polls, g.applier)
	report := func(id string) {
		t.Helper()
		if code := postReport(g.receiver, "alpha", id, "check_run", passedBaseRun); code != http.StatusAccepted {
			t.Fatalf("report %s: status %d", id, code)
		}
		received(t, "the joining of report "+id, w.joined)
		received(t, "the timer of report "+id, w.armed)
	}
	report("old")
	g.archive("alpha", "alpha")
	g.restore("alpha")
	report("new")
	sent := len(g.forge.seen())
	if fired := w.Advance(checkReadWait); fired != 2 {
		t.Fatalf("%d timers fired, want one for each run of the workspace", fired)
	}
	w.drained()
	heads := 0
	for _, request := range g.forge.seen()[sent:] {
		if request == "GET /repos/acme/app/commits/main" {
			heads++
		}
	}
	if heads != 1 {
		t.Fatalf("%d reads, want the new report's alone: %v", heads, g.forge.seen()[sent:])
	}
}

// A push during the wait of check reports is read at once: its change is
// observed before the wait ends, and the reports keep their own read.
func TestReportPush(t *testing.T) {
	f := newPostMergeFixture(t)
	h := useHistory(f, []int{1})
	w := watchReports(t, f.polls, f.applier)
	w.open("waiting", "check_run", passedBaseRun)
	pushed := make(chan error, 1)
	apply := f.applier.Handlers.Push
	f.applier.Handlers.Push = func(ctx context.Context, repository, ref string) error {
		err := apply(ctx, repository, ref)
		pushed <- err
		return err
	}
	f.applier.Submit(githubtrigger.WebhookDelivery{Workspace: "demo", ID: "push", Event: "push", Body: []byte(basePushBody)})
	if err := received(t, "the push's own read", pushed); err != nil {
		t.Fatal(err)
	}
	status, err := f.st.MonitorStatus(f.ctx, true, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(status.Drift, func(drift monitor.Drift) bool { return strings.Contains(drift.ID, "direct_push:app:pushed") }) || w.running() != 1 {
		t.Fatalf("drift=%+v timers=%d, want the push's drift while the report waits", status.Drift, w.running())
	}
	if _, kinds, _ := h.take(); kinds["head"] != 1 {
		t.Fatalf("requests of the push=%v, want one read", kinds)
	}
	w.fire(checkReadWait)
	w.drained()
	if _, kinds, _ := h.take(); kinds["comparison"] != 1 {
		t.Fatalf("requests of the report=%v, want one read", kinds)
	}
}

// A failed report ends the wait at once. Its failure is filed when that read
// still finds it, although a rerun replaces it later in the four minutes. The
// same history without a failed report is the control, and files nothing.
func TestFailedReportReadsBeforeTheRerun(t *testing.T) {
	for _, test := range []struct {
		name, event, body string
		early             bool
	}{
		{"failed check run", "check_run", baseCheckRun, true},
		{"timed out check suite", "check_suite", failedBaseSuite, true},
		{"cancelled check run", "check_run", strings.Replace(baseCheckRun, `"failure"`, `"cancelled"`, 1), false},
		{"passed check run", "check_run", passedBaseRun, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPostMergeFixture(t)
			w := watchReports(t, f.polls, f.applier)
			w.open("first", "check_run", passedBaseRun)
			w.Advance(30 * time.Second)
			f.checks.Store(failedRunRecord)
			w.submit("second", test.event, test.body)
			if test.early {
				received(t, "the read that the failed report starts before the timer", w.idle)
				w.drained()
				if f.postMergeObservations() != 1 || f.intakes.Load() != 1 {
					t.Fatalf("observations=%d tasks=%d before the timer, want the failure filed", f.postMergeObservations(), f.intakes.Load())
				}
			}
			f.checks.Store(passedRunRecord)
			if fired := w.Advance(checkReadWait); fired != 1 && !test.early || fired != 0 && test.early {
				t.Fatalf("%d timers fired after the rerun", fired)
			}
			w.drained()
			want := int32(0)
			if test.early {
				want = 1
			}
			if f.intakes.Load() != want || f.reads.Load() == 0 {
				t.Fatalf("tasks=%d requests=%d, want %d tasks", f.intakes.Load(), f.reads.Load(), want)
			}
		})
	}
}

// A failed report that arrives while a read runs starts the next read as soon as
// that one ends, with no timer.
func TestFailedReportDuringRead(t *testing.T) {
	f := newPostMergeFixture(t)
	w := watchReports(t, f.polls, f.applier)
	entered, release := make(chan struct{}), make(chan struct{})
	var checkReads atomic.Int32
	hold := func(request string) {
		if strings.Contains(request, "/check-runs") && checkReads.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	f.answered.Store(&hold)
	w.open("first", "check_run", passedBaseRun)
	w.fire(checkReadWait)
	received(t, "the first read", entered)
	f.checks.Store(failedRunRecord)
	w.submit("failed", "check_run", baseCheckRun)
	if checkReads.Load() != 1 {
		t.Fatal("two reads of one key at one time")
	}
	close(release)
	w.drained()
	if checkReads.Load() != 2 || f.intakes.Load() != 1 || len(w.armed) != 0 {
		t.Fatalf("check reads=%d tasks=%d timers=%d, want an immediate second read", checkReads.Load(), f.intakes.Load(), len(w.armed))
	}
}

// Fifteen failed reports of one burst cause at most three reads: one at once,
// one for the reports after it, and one more across a cut. A failed report ends
// a wait only once in four minutes, also when the key was idle in between.
func TestFailedReportsShareTheirReads(t *testing.T) {
	_, h, w := newReplay(t)
	reads := func(what string, want int) {
		t.Helper()
		if count, kinds, _ := h.take(); kinds["comparison"] != 4*want || count != want*repeatReadCost {
			t.Fatalf("%s: %d reads with %d requests, want %d", what, kinds["comparison"]/4, count, want)
		}
	}
	waiting := false
	for i := range 15 {
		w.submit(fmt.Sprintf("failed-%d", i), "check_run", baseCheckRun)
		if !waiting {
			// The report opened a group: either its read ran at once, or the
			// group waits.
			select {
			case <-w.idle:
			case <-w.armed:
				waiting = true
			case <-time.After(lifecycleLimit):
				t.Fatalf("report %d neither waits nor was read", i)
			}
		}
		w.Advance(10 * time.Second)
	}
	reads("15 failed reports within four minutes", 1)
	w.Advance(checkReadWait)
	w.drained()
	reads("the failures after the first", 1)
	w.open("across the cut", "check_run", passedBaseRun)
	w.fire(checkReadWait)
	w.drained()
	reads("a report across the cut", 1)
	t.Logf("requests: 15 failed reports and a cut %d in 3 reads", 3*repeatReadCost)

	// The four minutes start with the read that a failure brought forward.
	w.submit("again", "check_run", baseCheckRun)
	w.drained()
	reads("a failure after four minutes", 1)
	w.Advance(checkReadWait - time.Second)
	w.open("too soon", "check_run", baseCheckRun)
	reads("a failure one second too soon", 0)
	w.Advance(time.Second)
	w.submit("in time", "check_run", baseCheckRun)
	w.drained()
	reads("a failure after exactly four minutes", 1)
}

// A report whose group lost its context with another report joins again when it
// is retried, and nothing of the ended group stays.
func TestReportOutlivesItsGroup(t *testing.T) {
	settings := monitoredSettings("demo", config.Repo{Name: "app", GitHub: "acme/app", Base: "main"})
	q := newQuietReports(t, func(string) *config.Config { return settings })
	q.applier.RetryDelays = []time.Duration{0, 0}
	ctx, end := context.WithCancel(store.WithWorkspace(q.ctx, "demo"))
	first := make(chan error, 1)
	go func() { first <- q.polls.ChecksCompleted(ctx, "acme/app", []string{"main"}) }()
	received(t, "the joining of the first report", q.joined)
	received(t, "the timer of the group", q.armed)
	q.submit("second", "check_run", passedBaseRun)
	end()
	if err := received(t, "the end of the first report", first); !errors.Is(err, context.Canceled) {
		t.Fatalf("first report: %v", err)
	}
	received(t, "the second joining of the second report", q.joined)
	received(t, "the timer of the second group", q.armed)
	if reads := q.taken(); len(reads) != 0 {
		t.Fatalf("reads=%v before the second wait ended", reads)
	}
	q.fire(checkReadWait)
	q.drained()
	if got, want := q.taken(), []string{"demo acme/app"}; !slices.Equal(got, want) {
		t.Fatalf("reads=%v want %v", got, want)
	}
}

// A merge can bring in the merge of another task, as a crate's merge brings in
// its members. While such a task is unfinished, the merge's commits stay looked
// up, and the member completes. Without such a task the same history makes no
// lookup of a side commit.
func TestRecordedMember(t *testing.T) {
	for _, test := range []struct {
		name   string
		member bool
	}{{"unfinished member", true}, {"no member", false}} {
		t.Run(test.name, func(t *testing.T) {
			f := newPostMergeFixture(t)
			// merged-task is the task that merged the crate's branch into main.
			if test.member {
				if err := f.st.CreateTask(f.ctx, core.Task{ID: "member", Workspace: "demo", Repo: "app", BaseBranch: "conveyor/task-merged", Branch: "conveyor/task-member", State: core.TaskApproved, CreatedAt: time.Now().UTC()}); err != nil {
					t.Fatal(err)
				}
				if err := f.st.BindTaskApproval(f.ctx, "member", "member-head"); err != nil {
					t.Fatal(err)
				}
				if err := f.st.AppendEvent(f.ctx, core.Event{TaskID: "member", Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 42, "head_sha": "member-head"})}); err != nil {
					t.Fatal(err)
				}
			}
			at := time.Now().UTC().Format(time.RFC3339)
			memberPull := fmt.Sprintf(`{"number":42,"html_url":"https://github.com/acme/app/pull/42","merged_at":%q,"merged_by":{"login":"operator"},"merge_commit_sha":"merged-head","head":{"ref":"conveyor/task-member","sha":"member-head"}}`, at)
			scripted := f.polls.Runner
			var mu sync.Mutex
			var lookups []string
			f.polls.Runner = func(ctx context.Context, workspace, slug string) (func(context.Context, ...string) ([]byte, error), error) {
				run, err := scripted(ctx, workspace, slug)
				return func(ctx context.Context, args ...string) ([]byte, error) {
					if strings.Contains(args[3], "/pulls") {
						mu.Lock()
						lookups = append(lookups, strings.TrimPrefix(args[3], "repos/acme/app/"))
						mu.Unlock()
					}
					switch {
					case strings.HasSuffix(args[3], "/commits/merged-head/pulls"):
						return []byte("[" + memberPull + "]"), nil
					case strings.HasSuffix(args[3], "/pulls/42"):
						return []byte(memberPull), nil
					}
					return run(ctx, args...)
				}, err
			}
			f.checks.Store(failedRunRecord)
			f.deliver("push", "push", basePushBody)
			if f.postMergeObservations() != 1 {
				t.Fatal("the read did not reach the recorded merge's checks")
			}
			if !test.member {
				if len(lookups) != 0 {
					t.Fatalf("lookups=%v, want none", lookups)
				}
				return
			}
			if want := []string{"commits/merged-head/pulls", "pulls/42"}; !slices.Equal(lookups, want) {
				t.Fatalf("lookups=%v want %v", lookups, want)
			}
			task, err := f.st.GetTask(f.ctx, "member")
			if err != nil || task.State != core.TaskMerged {
				t.Fatalf("member state=%s err=%v, want it completed", task.State, err)
			}
			// The finished member needs no lookup any more.
			lookups = nil
			f.deliver("push again", "push", basePushBody)
			if len(lookups) != 0 {
				t.Fatalf("lookups after the member finished=%v, want none", lookups)
			}
		})
	}
}
