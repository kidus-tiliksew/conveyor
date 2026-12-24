package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/reports"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// fixForge is a stubbed GitHub boundary for the fix check. It answers commit
// reads by slug|ref and comparisons by base|head, fails what a test names,
// and counts every call. While gate is set, every call waits for it.
type fixForge struct {
	mu          sync.Mutex
	commits     map[string]string
	readErrors  map[string]error
	statuses    map[string]string
	compareErr  error
	baseReadErr error
	reads       map[string]int
	compares    int
	gate        chan struct{}
	entered     chan struct{}
	// afterRead and afterCompare run after a commit read or a comparison
	// returns, as another job of the workspace can act between two reads.
	afterRead    func(slug, ref string)
	afterCompare func()
}

func newFixForge() *fixForge {
	return &fixForge{commits: map[string]string{}, readErrors: map[string]error{}, statuses: map[string]string{}, reads: map[string]int{}, entered: make(chan struct{}, 64)}
}

func (f *fixForge) wait() {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		f.entered <- struct{}{}
		<-gate
	}
}

func (f *fixForge) ReadCommit(ctx context.Context, slug, ref string) (string, error) {
	commit, err := f.readCommit(ctx, slug, ref)
	f.mu.Lock()
	hook := f.afterRead
	f.mu.Unlock()
	if hook != nil {
		hook(slug, ref)
	}
	return commit, err
}

func (f *fixForge) readCommit(_ context.Context, slug, ref string) (string, error) {
	f.wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads[slug+"|"+ref]++
	if err := f.readErrors[slug+"|"+ref]; err != nil {
		return "", err
	}
	if err := f.readErrors[slug]; err != nil {
		return "", err
	}
	for key, commit := range f.commits {
		if keySlug, keyRef, _ := strings.Cut(key, "|"); keySlug == slug && strings.HasPrefix(keyRef, ref) {
			return commit, nil
		}
	}
	if f.baseReadErr != nil && len(ref) == 40 {
		return "", f.baseReadErr
	}
	return "", github.CommitNotFoundError(ref)
}

func (f *fixForge) Compare(ctx context.Context, slug, base, head string, arrived int) (feedback.CompareResult, error) {
	result, err := f.compare(ctx, slug, base, head, arrived)
	f.mu.Lock()
	hook := f.afterCompare
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return result, err
}

func (f *fixForge) compare(_ context.Context, _, base, head string, _ int) (feedback.CompareResult, error) {
	f.wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compares++
	if f.compareErr != nil {
		return feedback.CompareResult{}, f.compareErr
	}
	if status := f.statuses[base+"|"+head]; status != "" {
		return feedback.CompareResult{Status: status}, nil
	}
	return feedback.CompareResult{}, github.StatusError(http.StatusNotFound, errors.New("not found"))
}

func (f *fixForge) ReadLineChange(context.Context, string, string, string, int) (github.LineChange, error) {
	return github.LineChange{}, errors.New("the fix check reads no line")
}

func (f *fixForge) calls() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reads := 0
	for _, n := range f.reads {
		reads += n
	}
	return reads, f.compares
}

func (f *fixForge) set(apply func(*fixForge)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	apply(f)
}

const (
	fixMerge    = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	fixResolved = "abcdef0000000000000000000000000000000000"
	fixOther    = "abcdef1111111111111111111111111111111111"
)

// fixHarness is the report routes harness with the fix check's forge.
type fixHarness struct {
	*reportRoutesHarness
	fix *fixForge
}

func newFixHarness(t *testing.T) *fixHarness {
	t.Helper()
	h := &fixHarness{reportRoutesHarness: newReportRoutesHarness(t), fix: newFixForge()}
	h.server.feedbackForge = h.fix
	h.fix.commits["acme/app|"+fixResolved] = fixResolved
	h.fix.commits["acme/app|"+fixOther] = fixOther
	return h
}

// fixTask creates a merged task whose latest merge event names the
// repository and the merge commit as given.
func (h *fixHarness) fixTask(repository any, merge string) core.Task {
	h.t.Helper()
	id := fmt.Sprintf("%s-%d", core.NewTaskID(), readsTaskSequence.Add(1))
	task := core.Task{ID: id, Workspace: "alpha", Repo: "app", Title: "Fix " + id, Body: "Fix.", State: core.TaskMerged, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := h.st.CreateTask(h.ctx, task); err != nil {
		h.t.Fatal(err)
	}
	payload := map[string]any{"merge_commit_sha": merge}
	if repository != nil {
		payload["repository"] = repository
	}
	if err := h.st.AppendEvent(h.ctx, core.Event{TaskID: id, Kind: "merge.confirmed", Payload: core.JSONPayload(payload)}); err != nil {
		h.t.Fatal(err)
	}
	return task
}

// fixReport stores a report under key with the stated values and records
// the fix task.
func (h *fixHarness) fixReport(key string, task core.Task, edit func(*store.FeedbackReportEntry)) store.FeedbackReport {
	h.t.Helper()
	report := h.storeReport(key, func(entry *store.FeedbackReportEntry) {
		entry.Repository, entry.Commit = "app", fixResolved[:7]
		if edit != nil {
			edit(entry)
		}
	})
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: task.ID})
	return h.reportByKey(key)
}

// check runs one fix check of the report and waits for it.
func (h *fixHarness) check(report store.FeedbackReport) store.FeedbackReport {
	h.t.Helper()
	jobs, _ := h.server.acceptFeedbackJobs("alpha")
	jobs.checkFix("alpha", report.ID, report.FixTaskID)
	h.settle()
	return h.reportByKey(report.Key)
}

func fixEntries(report store.FeedbackReport) []store.FeedbackFixCheckEntry {
	if report.FixCheck == nil {
		return nil
	}
	return report.FixCheck.Entries
}

func (h *fixHarness) setRule(rule *store.EnvironmentVersionRule) {
	h.t.Helper()
	if _, err := h.st.UpdateEnvironment(h.ctx, h.environment.ID, store.EnvironmentPatch{VersionRuleSet: true, VersionRule: rule}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fixHarness) setRepos(repos ...config.Repo) {
	h.t.Helper()
	current, err := h.st.WorkspaceConfig(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.UpdateWorkspaceConfig(h.ctx, current.Version, &config.Config{Workspace: "alpha", Repos: repos}); err != nil {
		h.t.Fatal(err)
	}
}

// TestFeedbackFixCheckOutcomes covers every way one fix check attempt ends,
// against a stubbed forge client (component-feedback-reports invariant 31):
// what it stores, for how long, and whether it reads GitHub.
func TestFeedbackFixCheckOutcomes(t *testing.T) {
	future := time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		// setup prepares the forge and returns the fix task.
		setup   func(h *fixHarness) core.Task
		edit    func(*store.FeedbackReportEntry)
		answer  string
		reason  string
		retryAt *time.Time
		// reads and compares are the forge calls the attempt makes.
		reads, compares int
	}{
		{name: "equal commits contain", setup: func(h *fixHarness) core.Task { return h.fixTask("acme/app", fixResolved) }, answer: store.FeedbackFixContains, reads: 1},
		{name: "ahead contains", setup: func(h *fixHarness) core.Task {
			h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareAhead
			return h.fixTask("acme/app", fixMerge)
		}, answer: store.FeedbackFixContains, reads: 1, compares: 1},
		{name: "identical contains", setup: func(h *fixHarness) core.Task {
			h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareIdentical
			return h.fixTask("ACME/App", fixMerge)
		}, answer: store.FeedbackFixContains, reads: 1, compares: 1},
		{name: "behind does not contain", setup: func(h *fixHarness) core.Task {
			h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareBehind
			return h.fixTask("acme/app", fixMerge)
		}, answer: store.FeedbackFixDoesNotContain, reads: 1, compares: 1},
		{name: "diverged does not contain", setup: func(h *fixHarness) core.Task {
			h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareDiverged
			return h.fixTask("acme/app", fixMerge)
		}, answer: store.FeedbackFixDoesNotContain, reads: 1, compares: 1},
		{name: "a merge commit GitHub proves missing does not contain", setup: func(h *fixHarness) core.Task {
			return h.fixTask("acme/app", fixMerge)
		}, answer: store.FeedbackFixDoesNotContain, reads: 2, compares: 1},
		{name: "a 404 for a merge commit that exists keeps the failure", setup: func(h *fixHarness) core.Task {
			h.fix.commits["acme/app|"+fixMerge] = fixMerge
			return h.fixTask("acme/app", fixMerge)
		}, reason: string(github.ForgeStatus), reads: 2, compares: 1},
		{name: "a failed read of the merge commit keeps its category", setup: func(h *fixHarness) core.Task {
			h.fix.baseReadErr = github.StatusError(http.StatusBadGateway, errors.New("bad gateway"))
			return h.fixTask("acme/app", fixMerge)
		}, reason: string(github.ForgeStatus), reads: 2, compares: 1},
		{name: "a comparison failure keeps its category", setup: func(h *fixHarness) core.Task {
			h.fix.compareErr = github.StatusError(http.StatusInternalServerError, errors.New("server error"))
			return h.fixTask("acme/app", fixMerge)
		}, reason: string(github.ForgeStatus), reads: 1, compares: 1},
		{name: "another GitHub repository", setup: func(h *fixHarness) core.Task { return h.fixTask("acme/other", fixResolved) }, reason: store.FeedbackFixReasonOtherRepository, reads: 1},
		{name: "a merge event with no repository", setup: func(h *fixHarness) core.Task { return h.fixTask(nil, fixResolved) }, reason: store.FeedbackFixReasonOtherRepository, reads: 1},
		{name: "a merge event with an empty repository", setup: func(h *fixHarness) core.Task { return h.fixTask("", fixResolved) }, reason: store.FeedbackFixReasonOtherRepository, reads: 1},
		{name: "no match", setup: func(h *fixHarness) core.Task { return h.fixTask("acme/app", fixMerge) },
			edit: func(e *store.FeedbackReportEntry) { e.Commit = "1234567" }, reason: store.FeedbackReasonNoMatch, reads: 1},
		{name: "ambiguous", setup: func(h *fixHarness) core.Task {
			h.setRepos(config.Repo{Name: "app", URL: "https://example.test/app", Base: "main", GitHub: "acme/app"}, config.Repo{Name: "web", URL: "https://example.test/web", Base: "main", GitHub: "acme/web"})
			h.fix.commits["acme/web|"+fixResolved] = fixResolved
			return h.fixTask("acme/app", fixResolved)
		}, edit: func(e *store.FeedbackReportEntry) { e.Repository = "" }, reason: store.FeedbackReasonAmbiguous, reads: 2},
		{name: "no version rule", setup: func(h *fixHarness) core.Task { return h.fixTask("acme/app", fixMerge) },
			edit: func(e *store.FeedbackReportEntry) { e.Commit, e.Version = "", "1.2.3" }, reason: store.FeedbackReasonNoVersionRule},
		{name: "version rule mismatch", setup: func(h *fixHarness) core.Task {
			h.setRule(&store.EnvironmentVersionRule{Kind: store.EnvironmentCommitPattern, Text: "build-{commit}"})
			return h.fixTask("acme/app", fixMerge)
		}, edit: func(e *store.FeedbackReportEntry) { e.Commit, e.Version = "", "1.2.3" }, reason: store.FeedbackReasonRuleMismatch},
		{name: "a version read through the tag template contains", setup: func(h *fixHarness) core.Task {
			h.setRule(&store.EnvironmentVersionRule{Kind: store.EnvironmentTagTemplate, Text: "v{version}"})
			h.fix.commits["acme/app|refs/tags/v1.2.3"] = fixResolved
			return h.fixTask("acme/app", fixResolved)
		}, edit: func(e *store.FeedbackReportEntry) { e.Commit, e.Version = "", "1.2.3" }, answer: store.FeedbackFixContains, reads: 1},
		{name: "no repository", setup: func(h *fixHarness) core.Task {
			h.setRepos(config.Repo{Name: "app", URL: "https://example.test/app", Base: "main"})
			return h.fixTask("acme/app", fixMerge)
		}, reason: store.FeedbackReasonNoRepository},
		{name: "no GitHub App", setup: func(h *fixHarness) core.Task {
			h.fix.readErrors["acme/app"] = fmt.Errorf("token: %w", feedback.ErrNoGitHubApp)
			return h.fixTask("acme/app", fixMerge)
		}, reason: store.FeedbackReasonNoGitHubApp, reads: 1},
	}
	for _, category := range []struct {
		err     error
		reason  github.ForgeErrorCategory
		retryAt *time.Time
	}{
		{errors.New("connection reset"), github.ForgeRequest, nil},
		{github.StatusError(http.StatusBadGateway, errors.New("bad gateway")), github.ForgeStatus, nil},
		{&github.Error{Category: github.ForgeResponse, Err: errors.New("bad body")}, github.ForgeResponse, nil},
		{&github.Error{Category: github.ForgePermission, Err: errors.New("forbidden")}, github.ForgePermission, nil},
		{github.RateLimitedError(future, errors.New("rate limited")), github.ForgeRateLimited, &future},
		{&github.Error{Category: github.ForgeStatus, RetryAt: future, Err: errors.New("slow down")}, github.ForgeStatus, &future},
	} {
		cases = append(cases, struct {
			name            string
			setup           func(h *fixHarness) core.Task
			edit            func(*store.FeedbackReportEntry)
			answer          string
			reason          string
			retryAt         *time.Time
			reads, compares int
		}{name: "forge failure " + string(category.reason) + fmt.Sprint(category.retryAt != nil), setup: func(h *fixHarness) core.Task {
			h.fix.readErrors["acme/app"] = category.err
			return h.fixTask("acme/app", fixMerge)
		}, reason: string(category.reason), retryAt: category.retryAt, reads: 1})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newFixHarness(t)
			task := c.setup(h)
			report := h.check(h.fixReport("crash", task, c.edit))
			entries := fixEntries(report)
			if len(entries) != 1 || entries[0].Answer != c.answer || entries[0].Reason != c.reason {
				t.Fatalf("entries=%+v, want answer %q reason %q", entries, c.answer, c.reason)
			}
			if (entries[0].RetryAt == nil) != (c.retryAt == nil) || (c.retryAt != nil && !entries[0].RetryAt.Equal(*c.retryAt)) {
				t.Fatalf("retry_at=%v, want %v", entries[0].RetryAt, c.retryAt)
			}
			// The save records the moment it holds the report write lock:
			// the attempt's time plus the real wait, cut to the microsecond.
			if entries[0].At.Before(store.EnvironmentTime(h.clock())) || !entries[0].At.Before(h.clock().Add(time.Second)) || entries[0].FixTaskID != task.ID {
				t.Fatalf("entry=%+v, want the attempt's time and fix task", entries[0])
			}
			if reads, compares := h.fix.calls(); reads != c.reads || compares != c.compares {
				t.Fatalf("reads=%d compares=%d, want %d and %d", reads, compares, c.reads, c.compares)
			}
			// The reason's keep decides when the check is due again.
			until, expires := store.FeedbackFixKeptUntil(entries[0])
			switch {
			case c.answer != "" && expires:
				t.Fatal("an answer expires")
			case store.FeedbackFixForgeReason(c.reason):
				want := entries[0].At.Add(store.FeedbackFixForgeReasonKeep)
				if c.retryAt != nil && c.retryAt.After(want) {
					want = *c.retryAt
				}
				if !until.Equal(want) {
					t.Fatalf("kept until %v, want %v", until, want)
				}
			case c.reason != "":
				if !until.Equal(entries[0].At.Add(store.FeedbackFixReasonKeep)) {
					t.Fatalf("kept until %v, want 24 hours", until)
				}
			}
			if c.reason == string(github.ForgeRateLimited) {
				if _, held := h.server.feedbackWorker().backoff.forgeHold("alpha", h.clock()); !held {
					t.Fatal("a rate limit set no hold")
				}
			}
		})
	}
}

// TestFeedbackFixCheckReadsNothingWhenIneligible proves that an attempt for
// a fix task that is not merged, closed without merging, or whose latest
// merge event holds no full commit ID, and one for an entry that states no
// commit and no version, reads nothing from GitHub, claims nothing, and
// writes nothing.
func TestFeedbackFixCheckReadsNothingWhenIneligible(t *testing.T) {
	h := newFixHarness(t)
	open := h.openTask()
	cancelled := core.Task{ID: fmt.Sprintf("%s-%d", core.NewTaskID(), readsTaskSequence.Add(1)), Workspace: "alpha", Repo: "app", Title: "Closed", Body: "Closed.", State: core.TaskClosed, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := h.st.CreateTask(h.ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	cases := map[string]store.FeedbackReport{
		"not merged":         h.fixReport("unmerged", open, nil),
		"closed unmerged":    h.fixReport("cancelled", cancelled, nil),
		"no merge commit":    h.fixReport("no-merge-commit", h.fixTask("acme/app", "not-a-commit"), nil),
		"short merge commit": h.fixReport("short-merge-commit", h.fixTask("acme/app", fixMerge[:12]), nil),
		"no commit":          h.fixReport("no-commit", h.fixTask("acme/app", fixMerge), func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "", "" }),
	}
	for name, report := range cases {
		after := h.check(report)
		if after.FixCheckNextAttemptAt != nil || after.FixCheck != nil {
			t.Fatalf("%s: the attempt claimed or wrote %+v %+v", name, after.FixCheckNextAttemptAt, after.FixCheck)
		}
	}
	if reads, compares := h.fix.calls(); reads != 0 || compares != 0 {
		t.Fatalf("reads=%d compares=%d, want none", reads, compares)
	}
}

// TestFeedbackFixCheckRefusalsStoreNothing proves that a read the hold or
// the allowance refuses stores nothing and sends nothing, and that a later
// attempt after the minute runs the check.
func TestFeedbackFixCheckRefusalsStoreNothing(t *testing.T) {
	t.Run("the hold", func(t *testing.T) {
		h := newFixHarness(t)
		h.server.feedbackWorker().backoff.recordRateLimit("alpha", github.RateLimitedError(h.clock().Add(30*time.Second), errors.New("limited")), h.clock())
		report := h.check(h.fixReport("crash", h.fixTask("acme/app", fixResolved), nil))
		if report.FixCheck != nil || report.FixCheckNextAttemptAt == nil {
			t.Fatalf("under the hold: check=%+v next=%v, want a claim and nothing stored", report.FixCheck, report.FixCheckNextAttemptAt)
		}
		if reads, _ := h.fix.calls(); reads != 0 {
			t.Fatalf("reads=%d under the hold", reads)
		}
		h.advance(time.Minute + time.Second)
		if report = h.check(report); len(fixEntries(report)) != 1 || fixEntries(report)[0].Answer != store.FeedbackFixContains {
			t.Fatalf("after the hold=%+v", fixEntries(report))
		}
	})
	t.Run("the allowance", func(t *testing.T) {
		h := newFixHarness(t)
		keys := make([]store.FeedbackComparisonKey, store.FeedbackComparisonsPerMinute)
		for i := range keys {
			keys[i] = store.FeedbackComparisonKey{Repository: "acme/app", Base: readsCommit("a"), Head: fmt.Sprintf("%040x", i+1)}
		}
		if admitted, err := h.st.AdmitFeedbackComparisons(h.ctx, keys, h.clock(), 0); err != nil || len(admitted) != len(keys) {
			t.Fatalf("admitted=%d err=%v", len(admitted), err)
		}
		report := h.check(h.fixReport("crash", h.fixTask("acme/app", fixResolved), nil))
		if report.FixCheck != nil {
			t.Fatalf("with the allowance spent: %+v", report.FixCheck)
		}
		if reads, _ := h.fix.calls(); reads != 0 {
			t.Fatalf("reads=%d with the allowance spent", reads)
		}
		h.advance(time.Minute + time.Second)
		if report = h.check(report); len(fixEntries(report)) != 1 {
			t.Fatalf("after the minute=%+v", fixEntries(report))
		}
	})
}

// TestFeedbackFixCheckAlternatingCommits proves that two stated commits that
// alternate are each read from GitHub once: the answer for each is kept and
// used when it is the latest entry again.
func TestFeedbackFixCheckAlternatingCommits(t *testing.T) {
	h := newFixHarness(t)
	h.fix.statuses[fixMerge+"|"+fixResolved] = store.FeedbackCompareAhead
	h.fix.statuses[fixMerge+"|"+fixOther] = store.FeedbackCompareBehind
	task := h.fixTask("acme/app", fixMerge)
	report := h.fixReport("crash", task, nil)
	commits := []string{fixResolved[:7], fixOther[:7], fixResolved[:7], fixOther[:7], fixResolved[:7]}
	for i, commit := range commits {
		h.advance(time.Minute)
		h.storeReport("crash", func(entry *store.FeedbackReportEntry) { entry.Repository, entry.Commit = "app", commit })
		report = h.check(h.reportByKey("crash"))
		entry, kept := store.FeedbackFixLookup(report, fixMerge, h.clock())
		want := store.FeedbackFixContains
		if commit == fixOther[:7] {
			want = store.FeedbackFixDoesNotContain
		}
		if !kept || entry.Answer != want {
			t.Fatalf("round %d: entry=%+v kept=%v, want %s", i, entry, kept, want)
		}
	}
	if h.fix.reads["acme/app|"+fixResolved[:7]] != 1 || h.fix.reads["acme/app|"+fixOther[:7]] != 1 || h.fix.compares != 2 {
		t.Fatalf("reads=%v compares=%d, want one read and one comparison for each commit", h.fix.reads, h.fix.compares)
	}
	if entries := fixEntries(report); len(entries) != 2 {
		t.Fatalf("entries=%+v, want two", entries)
	}
}

// TestFeedbackFixCheckUsesStoredComparison proves that a stored comparison is
// read first and GitHub is not asked again, and that a comparison the check
// reads is stored for live status too.
func TestFeedbackFixCheckUsesStoredComparison(t *testing.T) {
	h := newFixHarness(t)
	if err := h.st.RecordFeedbackComparisons(h.ctx, []store.FeedbackComparison{{FeedbackComparisonKey: store.FeedbackComparisonKey{Repository: "acme/app", Base: fixMerge, Head: fixResolved}, Status: store.FeedbackCompareAhead, ComparedAt: h.clock()}}); err != nil {
		t.Fatal(err)
	}
	report := h.check(h.fixReport("crash", h.fixTask("acme/app", fixMerge), nil))
	if entries := fixEntries(report); len(entries) != 1 || entries[0].Answer != store.FeedbackFixContains {
		t.Fatalf("entries=%+v", entries)
	}
	if _, compares := h.fix.calls(); compares != 0 {
		t.Fatalf("compares=%d with a stored comparison", compares)
	}
	h.fix.set(func(f *fixForge) { f.statuses[fixMerge+"|"+fixOther] = store.FeedbackCompareDiverged })
	h.advance(time.Minute)
	h.storeReport("crash", func(entry *store.FeedbackReportEntry) { entry.Repository, entry.Commit = "app", fixOther[:7] })
	h.check(h.reportByKey("crash"))
	stored, err := h.st.ListFeedbackComparisons(h.ctx, []store.FeedbackComparisonKey{{Repository: "acme/app", Base: fixMerge, Head: fixOther}})
	if err != nil || len(stored) != 1 || stored[0].Status != store.FeedbackCompareDiverged {
		t.Fatalf("stored comparison=%+v err=%v", stored, err)
	}
}

// TestFeedbackFixStatusServed covers fix_status on every read path from the
// one function: the HTTP list, the single read, the fix-task act answer, MCP
// list_feedback_reports, and the Inbox item. A report with no fix task
// serves null. The states follow the check's answers and live status.
func TestFeedbackFixStatusServed(t *testing.T) {
	early, merge, deployed := readsCommit("a1a1a1a1"), readsCommit("b2b2b2b2"), readsCommit("c3c3c3c3")
	h := &fixHarness{reportRoutesHarness: &reportRoutesHarness{readsHarness: newReadsHarness(t, early, merge, deployed)}}
	h.userCtx = store.WithActor(h.ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser})
	t.Cleanup(h.settle)
	fix := h.merged(h.ctx, merge, "")
	plain := h.storeReport("plain", nil)
	// The fix task is not live yet: no environment holds a deploy.
	came := h.storeReport("came", func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", deployed[:12] })
	quiet := h.storeReport("quiet", func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", early[:12] })
	bare := h.storeReport("bare", nil)
	unmerged := h.storeReport("unmerged", func(e *store.FeedbackReportEntry) { e.Commit = deployed[:12] })
	for _, report := range []store.FeedbackReport{came, quiet, bare} {
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})
	}
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: unmerged.ID, TaskID: h.openTask().ID})
	statusOf := func(served map[string]any) map[string]any {
		status, _ := served["fix_status"].(map[string]any)
		return status
	}
	requireState := func(name string, served map[string]any, state string, merged bool) map[string]any {
		t.Helper()
		status := statusOf(served)
		if status == nil || status["state"] != state || status["fix_merged"] != merged {
			t.Fatalf("%s: fix_status=%v, want %s merged=%v", name, served["fix_status"], state, merged)
		}
		return status
	}
	if served := h.detail(plain.ID); served["fix_status"] != nil {
		t.Fatalf("a report with no fix task serves %v", served["fix_status"])
	}
	requireState("unmerged", h.detail(unmerged.ID), reports.FixNotLiveYet, false)
	// The read asks for the fix check of each report it serves, and the
	// check answers in the background.
	h.detail(came.ID)
	h.detail(quiet.ID)
	h.settle()
	requireState("came back before the fix is live", h.detail(came.ID), reports.FixCameBack, true)
	requireState("not live yet", h.detail(quiet.ID), reports.FixNotLiveYet, true)
	bareStatus := requireState("not live yet, no commit", h.detail(bare.ID), reports.FixNotLiveYet, true)
	if bareStatus["pending"] != false {
		t.Fatalf("bare status=%v", bareStatus)
	}

	// The fix goes live: a watcher signal runs a version that contains it.
	h.advance(feedbackSignalWindow)
	h.accept(feedbackSignalBody("api", deployed))
	h.settle()
	arrival := store.EnvironmentTime(h.clock())
	h.detail(quiet.ID)
	h.settle()
	quietStatus := requireState("quiet since live", h.detail(quiet.ID), reports.FixQuietSinceLive, true)
	if quietStatus["live_since"] != arrival.Format(time.RFC3339Nano) || quietStatus["pending"] != false {
		t.Fatalf("quiet status=%v, want live_since %v", quietStatus, arrival)
	}
	noCommit := requireState("unknown, no commit", h.detail(bare.ID), reports.FixUnknown, true)
	if noCommit["reason"] != store.FeedbackFixReasonNoCommit || noCommit["pending"] != false {
		t.Fatalf("no-commit status=%v", noCommit)
	}
	requireState("came back while live", h.detail(came.ID), reports.FixCameBack, true)

	// Every path serves the same status from the one function.
	detail := h.detail(quiet.ID)
	list := map[string]map[string]any{}
	response := h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports", "")
	var listed []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	for _, served := range listed {
		list[served["id"].(string)] = served
	}
	if fmt.Sprint(list[quiet.ID]["fix_status"]) != fmt.Sprint(detail["fix_status"]) || list[plain.ID]["fix_status"] != nil {
		t.Fatalf("list fix_status=%v, detail %v", list[quiet.ID]["fix_status"], detail["fix_status"])
	}
	page := readAs(t, h.handler, h.manager(), "list_feedback_reports", map[string]any{"workspace_id": "alpha"})
	for _, item := range page.Items {
		var served map[string]any
		if err := json.Unmarshal(item, &served); err != nil {
			t.Fatal(err)
		}
		if want := list[served["id"].(string)]; fmt.Sprint(served["fix_status"]) != fmt.Sprint(want["fix_status"]) {
			t.Fatalf("MCP %s fix_status=%v, HTTP %v", served["id"], served["fix_status"], want["fix_status"])
		}
	}
	act := h.want(http.StatusOK, http.MethodPut, "/v1/feedback-reports/"+quiet.ID+"/fix-task", fmt.Sprintf(`{"task_id":%q}`, fix.ID))
	var answered map[string]any
	if err := json.Unmarshal(act.Body.Bytes(), &answered); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(answered["fix_status"]) != fmt.Sprint(detail["fix_status"]) {
		t.Fatalf("act answer fix_status=%v, detail %v", answered["fix_status"], detail["fix_status"])
	}
	// The Inbox item: a closed report that a later entry reopens is in the
	// Inbox with its fix task.
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: came.ID, Reason: "fixed"})
	h.advance(time.Minute)
	h.storeReport("came", func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", deployed[:12] })
	inbox := h.inbox("")
	found := false
	for _, item := range inbox.items {
		var served map[string]any
		if json.Unmarshal(item["report"], &served) != nil || served["id"] != came.ID {
			continue
		}
		found = true
		if fmt.Sprint(served["fix_status"]) != fmt.Sprint(h.detail(came.ID)["fix_status"]) {
			t.Fatalf("Inbox fix_status=%v, detail %v", served["fix_status"], h.detail(came.ID)["fix_status"])
		}
		requireServedFieldNames(t, served)
	}
	if !found {
		t.Fatalf("the reopened report is not in the Inbox: %v", inbox.items)
	}
	requireServedFieldNames(t, h.detail(quiet.ID))
}

// TestFeedbackFixStatusPendingPerEnvironment proves that a live status
// answer missing in one environment leaves only that environment's report
// pending: a report of another environment on the same page states its
// status.
func TestFeedbackFixStatusPendingPerEnvironment(t *testing.T) {
	early, merge, deployed, other := readsCommit("a1a1a1a1"), readsCommit("b2b2b2b2"), readsCommit("c3c3c3c3"), readsCommit("d4d4d4d4")
	h := &fixHarness{reportRoutesHarness: &reportRoutesHarness{readsHarness: newReadsHarness(t, early, merge, deployed, other)}}
	h.userCtx = store.WithActor(h.ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser})
	t.Cleanup(h.settle)
	fix := h.merged(h.ctx, merge, "")
	staging := h.create(`{"name":"Staging"}`)
	stagingKey := h.issue(staging.ID)
	// Production runs deployed, compared at once. Staging runs other, whose
	// comparison GitHub rate-limits, so its status stays left out.
	h.forge.limit("compare|acme/app|"+merge+"|"+other, true)
	h.advance(feedbackSignalWindow)
	h.accept(feedbackSignalBody("api", deployed))
	if code := h.signal(stagingKey.Value, feedbackSignalBody("api", other)).Code; code != http.StatusAccepted {
		t.Fatalf("staging signal=%d", code)
	}
	h.settle()
	production := h.storeReport("production", func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", early[:12] })
	if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: staging.ID, KeyID: stagingKey.ID, ArrivedAt: h.clock(),
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "staging", Summary: "Staging failed", Repository: "app", Commit: early[:12]}}})); err != nil {
		t.Fatal(err)
	}
	var stagingReport store.FeedbackReport
	reportsOf, err := h.st.ListEnvironmentFeedbackReports(h.ctx, staging.ID)
	if err != nil || len(reportsOf) != 1 {
		t.Fatalf("staging reports=%+v err=%v", reportsOf, err)
	}
	stagingReport = reportsOf[0]
	// The staging comparison's rate limit holds the fix check's reads too,
	// so each report's answer is stored as a check would store it.
	for _, report := range []store.FeedbackReport{production, stagingReport} {
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})
		if applied, err := h.st.SaveFeedbackFixCheck(h.ctx, store.FeedbackFixCheckSave{ReportID: report.ID, Latest: report.Latest, FixTaskID: fix.ID, MergeCommit: merge,
			Answer: store.FeedbackFixDoesNotContain, At: h.clock()}); err != nil || !applied {
			t.Fatalf("save the answer of %s: applied=%v err=%v", report.ID, applied, err)
		}
	}
	response := h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports", "")
	var listed []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	statuses := map[string]map[string]any{}
	for _, served := range listed {
		statuses[served["id"].(string)], _ = served["fix_status"].(map[string]any)
	}
	if status := statuses[stagingReport.ID]; status["state"] != reports.FixUnknown || status["reason"] != store.FeedbackReasonPending || status["pending"] != true {
		t.Fatalf("staging fix_status=%v, want unknown and pending", status)
	}
	if status := statuses[production.ID]; status["state"] != reports.FixQuietSinceLive || status["pending"] != false {
		t.Fatalf("production fix_status=%v, want quiet_since_live", status)
	}
}

// fixReadCountingStore counts the store reads the fix status of one answer
// makes.
type fixReadCountingStore struct {
	store.Backend
	mu    sync.Mutex
	reads map[string]int
}

func (s *fixReadCountingStore) count(ctx context.Context, name string) {
	// The background work runs as the system. Only the reads of the answer
	// are counted.
	if actor, err := store.RequireActor(ctx); err == nil && actor.ID == store.SystemActor().ID {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[name]++
}

func (s *fixReadCountingStore) total() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for name, n := range s.reads {
		out[name] = n
	}
	s.reads = map[string]int{}
	return out
}

func (s *fixReadCountingStore) ListFeedbackMergedTasks(ctx context.Context, query store.FeedbackMergedTaskQuery) ([]store.FeedbackMergedTask, error) {
	s.count(ctx, "ListFeedbackMergedTasks")
	if len(query.TaskIDs) == 0 {
		s.count(ctx, "merged tasks read with no ID")
	}
	return s.Backend.ListFeedbackMergedTasks(ctx, query)
}

func (s *fixReadCountingStore) ListEnvironments(ctx context.Context, query store.EnvironmentListQuery) ([]store.Environment, error) {
	s.count(ctx, "ListEnvironments")
	return s.Backend.ListEnvironments(ctx, query)
}

func (s *fixReadCountingStore) ReadFeedbackInputs(ctx context.Context, ids []string) (store.FeedbackInputs, error) {
	s.count(ctx, "ReadFeedbackInputs")
	return s.Backend.ReadFeedbackInputs(ctx, ids)
}

func (s *fixReadCountingStore) ListFeedbackBranchHeads(ctx context.Context) ([]store.FeedbackBranchHead, error) {
	s.count(ctx, "ListFeedbackBranchHeads")
	return s.Backend.ListFeedbackBranchHeads(ctx)
}

func (s *fixReadCountingStore) ListFeedbackComparisons(ctx context.Context, keys []store.FeedbackComparisonKey) ([]store.FeedbackComparison, error) {
	s.count(ctx, "ListFeedbackComparisons")
	return s.Backend.ListFeedbackComparisons(ctx, keys)
}

// TestFeedbackFixStatusFixedReads proves that one answer makes a fixed
// number of store reads for the fix status, however many reports it serves:
// a page of 50 makes the same reads as a page of 2, no merged-task read goes
// without an ID, and the read calls no forge. A failed read fails the answer
// with no partial list.
func TestFeedbackFixStatusFixedReads(t *testing.T) {
	early, merge, deployed := readsCommit("a1a1a1a1"), readsCommit("b2b2b2b2"), readsCommit("c3c3c3c3")
	h := &fixHarness{reportRoutesHarness: &reportRoutesHarness{readsHarness: newReadsHarness(t, early, merge, deployed)}}
	h.userCtx = store.WithActor(h.ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser})
	t.Cleanup(h.settle)
	h.advance(feedbackSignalWindow)
	h.accept(feedbackSignalBody("api", deployed))
	h.settle()
	for i := range 50 {
		fix := h.merged(h.ctx, merge, "")
		report := h.storeReport(fmt.Sprintf("crash-%02d", i), func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", early[:12] })
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})
	}
	// A first read asks for every check, and the checks answer, so the
	// measured reads ask for no further work.
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?limit=50", "")
	h.settle()
	counting := &fixReadCountingStore{Backend: h.st, reads: map[string]int{}}
	h.server.Store = counting
	forgeCalls := h.forge.count()
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?limit=2", "")
	small := counting.total()
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?limit=50", "")
	large := counting.total()
	if fmt.Sprint(small) != fmt.Sprint(large) || small["ListFeedbackMergedTasks"] != 1 || small["ReadFeedbackInputs"] != 1 || small["merged tasks read with no ID"] != 0 {
		t.Fatalf("reads for 2 reports=%v, for 50=%v, want the same fixed reads", small, large)
	}
	h.settle()
	if h.forge.count() != forgeCalls {
		t.Fatal("a read called the forge")
	}
}

// TestFeedbackFixCheckAsks proves who asks for a fix check: a read asks once
// for each report it serves whose check is due; an MCP page asks only for
// its own admitted reports; a watcher signal asks for its environment and a
// GitHub deployment report asks for none; and the report route answers
// before any forge call.
func TestFeedbackFixCheckAsks(t *testing.T) {
	h := newFixHarness(t)
	asked := map[string]int{}
	var mu sync.Mutex
	h.server.feedbackFixAsked = func(_, reportID string) {
		mu.Lock()
		defer mu.Unlock()
		asked[reportID]++
	}
	taken := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := asked
		asked = map[string]int{}
		return out
	}
	task := h.fixTask("acme/app", fixResolved)
	first := h.fixReport("first", task, nil)
	second := h.fixReport("second", task, nil)
	h.fixReport("third", task, nil)
	// Hold the forge, so no check answers while the reads ask.
	gate := make(chan struct{})
	h.fix.set(func(f *fixForge) { f.gate = gate })
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	// An MCP page of one asks for its one admitted report, and the check it
	// asked claims that report.
	page := readAs(t, h.handler, h.manager(), "list_feedback_reports", map[string]any{"workspace_id": "alpha", "limit": 1})
	if len(page.Items) != 1 {
		t.Fatalf("MCP page=%+v", page)
	}
	var item map[string]any
	if err := json.Unmarshal(page.Items[0], &item); err != nil {
		t.Fatal(err)
	}
	if got := taken(); len(got) != 1 || got[item["id"].(string)] != 1 {
		t.Fatalf("an MCP page of one asked %v", got)
	}
	select {
	case <-h.fix.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the asked check made no forge call")
	}
	// A list asks once for each other report: the claimed one is not due.
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports", "")
	if got := taken(); len(got) != 2 || got[item["id"].(string)] != 0 || got[first.ID]+got[second.ID] < 1 {
		t.Fatalf("a list asked %v, want each unclaimed report once", got)
	}
	close(gate)
	h.settle()
	// Every report is answered now, so a read asks for nothing.
	h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports", "")
	if got := taken(); len(got) != 0 {
		t.Fatalf("a read of answered reports asked %v", got)
	}

	// The report route answers while every forge call is held, and asks for
	// the check of the report it updated.
	h.fix.set(func(f *fixForge) {
		f.gate = make(chan struct{})
		f.statuses[fixResolved+"|"+fixOther] = store.FeedbackCompareBehind
	})
	h.advance(time.Minute + time.Second)
	response := h.acceptReport(reportBody(reportEntryJSON("first", `"repository":"app","commit":"abcdef1"`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("report status=%d", response.Code)
	}
	if entry, kept := store.FeedbackFixLookup(h.reportByKey("first"), fixResolved, h.clock()); kept {
		t.Fatalf("an answer before the forge answered: %+v", entry)
	}
	h.fix.set(func(f *fixForge) { close(f.gate); f.gate = nil })
	h.settle()
	if entry, kept := store.FeedbackFixLookup(h.reportByKey("first"), fixResolved, h.clock()); !kept || entry.Answer != store.FeedbackFixDoesNotContain {
		t.Fatalf("after the report route=%+v kept=%v", entry, kept)
	}

	// A GitHub deployment report asks for no check, and a watcher signal
	// asks for the environment's due reports.
	h.advance(time.Minute)
	h.storeReport("second", func(e *store.FeedbackReportEntry) { e.Repository, e.Commit = "app", fixOther[:7] })
	before := h.reportByKey("second").FixCheckNextAttemptAt
	h.server.enqueueFeedbackSignal("alpha", store.FeedbackSignal{EnvironmentID: h.environment.ID, ArrivedAt: h.clock()})
	h.settle()
	if after := h.reportByKey("second").FixCheckNextAttemptAt; !after.Equal(*before) {
		t.Fatalf("a GitHub deployment report asked for a check: %v then %v", before, after)
	}
	h.advance(feedbackSignalWindow)
	h.accept(feedbackMinimalSignal)
	h.settle()
	if entry, kept := store.FeedbackFixLookup(h.reportByKey("second"), fixResolved, h.clock()); !kept || entry.Answer != store.FeedbackFixDoesNotContain {
		t.Fatalf("after a watcher signal=%+v kept=%v", entry, kept)
	}
}

// TestFeedbackFixStatusNotLiveCases proves, through the one read, the cases
// that invariant 30 counts as not live: an archived environment, an
// environment that holds no deploy of the fix task's repository, and a fix
// task whose latest merge event holds no full commit ID. Each serves
// not_live_yet with fix_merged true.
func TestFeedbackFixStatusNotLiveCases(t *testing.T) {
	early, merge, deployed := readsCommit("a1a1a1a1"), readsCommit("b2b2b2b2"), readsCommit("c3c3c3c3")
	h := &fixHarness{reportRoutesHarness: &reportRoutesHarness{readsHarness: newReadsHarness(t, early, merge, deployed)}}
	h.userCtx = store.WithActor(h.ctx, store.Actor{ID: "user:usr-operator", Role: core.ActorUser})
	t.Cleanup(h.settle)
	fix := h.merged(h.ctx, merge, "")
	noCommit := h.merged(h.ctx, "not-a-commit", "")
	staging := h.create(`{"name":"Staging"}`)
	stagingKey := h.issue(staging.ID)
	quiet := h.create(`{"name":"QA"}`)
	quietKey := h.issue(quiet.ID)
	// Production and staging run a version that contains the fix.
	h.advance(feedbackSignalWindow)
	h.accept(feedbackSignalBody("api", deployed))
	if code := h.signal(stagingKey.Value, feedbackSignalBody("api", deployed)).Code; code != http.StatusAccepted {
		t.Fatalf("staging signal=%d", code)
	}
	h.settle()
	record := func(environmentID, keyID, key string) store.FeedbackReport {
		t.Helper()
		if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: environmentID, KeyID: keyID, ArrivedAt: h.clock(),
			Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: key, Summary: "Failed " + key, Repository: "app", Commit: early[:12]}}})); err != nil {
			t.Fatal(err)
		}
		listed, err := h.st.ListEnvironmentFeedbackReports(h.ctx, environmentID)
		if err != nil {
			t.Fatal(err)
		}
		for _, report := range listed {
			if report.Key == key {
				return report
			}
		}
		t.Fatalf("no report %s", key)
		return store.FeedbackReport{}
	}
	archived := record(staging.ID, stagingKey.ID, "archived")
	irrelevant := record(quiet.ID, quietKey.ID, "irrelevant")
	production := record(h.environment.ID, h.key.ID, "production")
	unusable := record(h.environment.ID, h.key.ID, "unusable")
	for _, report := range []store.FeedbackReport{archived, irrelevant, production} {
		h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: report.ID, TaskID: fix.ID})
	}
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: unusable.ID, TaskID: noCommit.ID})
	archive := true
	if _, err := h.st.UpdateEnvironment(h.ctx, staging.ID, store.EnvironmentPatch{Archived: &archive}); err != nil {
		t.Fatal(err)
	}
	h.detail(production.ID)
	h.settle()
	for name, report := range map[string]store.FeedbackReport{"archived environment": archived, "no deploy of the repository": irrelevant, "merge event without a commit": unusable} {
		status, _ := h.detail(report.ID)["fix_status"].(map[string]any)
		if status["state"] != reports.FixNotLiveYet || status["fix_merged"] != true || status["pending"] != false {
			t.Fatalf("%s: fix_status=%v, want not_live_yet with fix_merged true", name, status)
		}
	}
	if status, _ := h.detail(production.ID)["fix_status"].(map[string]any); status["state"] != reports.FixQuietSinceLive {
		t.Fatalf("production fix_status=%v, want quiet_since_live", status)
	}
	h.settle()
	// The reads ask for the checks of the archived and irrelevant reports,
	// which run in the background. A fix task with no usable merge commit
	// has no check: nothing is claimed for it.
	if after := h.reportByKey("unusable"); after.FixCheckNextAttemptAt != nil || after.FixCheck != nil {
		t.Fatalf("a fix task without a merge commit was checked: %+v %+v", after.FixCheckNextAttemptAt, after.FixCheck)
	}
}
