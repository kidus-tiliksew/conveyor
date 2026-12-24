package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/reports"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The fix check (component-feedback-reports invariants 30 and 31;
// feature-production-feedback-fixes FX-1). A check answers one question
// about the latest entry of a report whose fix task is merged: does its
// commit contain the fix task's merge commit? It runs on the background
// queue of component-production-feedback invariant 28 and never in a route
// or a read. Its reads of GitHub go through feedbackAttemptForge and are
// admitted one at a time against the workspace's 60 requests a minute, so
// they keep the hold after a rate limit. A read that the allowance or the
// hold refuses stores nothing, and a later ask runs the check again.

// Admission key prefixes of the fix check's reads. A Git ref name cannot
// hold a colon, and a comparison key holds a full commit ID as its base, so
// none of these keys is a branch read or a comparison, and nothing stores one
// as a comparison.
const (
	// feedbackFixResolvePrefix starts the key of one candidate repository's
	// commit read for one stated entry of one report.
	feedbackFixResolvePrefix = "fix-resolve:"
	// feedbackFixBasePrefix starts the key of the read of a merge commit
	// that tells a missing commit from a comparison GitHub cannot answer.
	feedbackFixBasePrefix = "fix-base:"
)

// feedbackFixChecksRequest asks for the fix checks of an environment's due
// reports. A nil key list asks for every due report, as an accepted watcher
// signal does. Otherwise only the reports of the listed problem keys are
// asked for, as the report route asks for the reports it stored or updated.
type feedbackFixChecksRequest struct {
	environmentID string
	keys          []string
}

// feedbackFixCheckRequest asks for one fix check of one report, for the fix
// task the asker saw. A claim for a report that now names another fix task
// is refused.
type feedbackFixCheckRequest struct {
	reportID  string
	fixTaskID string
}

// checkDueFixes queues one job that reads the environment's due
// reports and queues the fix check of each that the request names. The
// report route and an accepted watcher signal call it only after their
// answer is written and flushed.
func (env feedbackJobEnv) checkDueFixes(workspace, environmentID string, keys []string) {
	// A report with no environment is a reply message, and no fix check
	// runs for one (component-feedback-reports invariant 37).
	if environmentID == "" {
		return
	}
	request := &feedbackFixChecksRequest{environmentID: environmentID}
	key := "fix-checks:" + workspace + ":" + environmentID
	if keys != nil {
		request.keys = slices.Clone(keys)
		sorted := slices.Clone(keys)
		slices.Sort(sorted)
		digests := make([]string, len(sorted))
		for i, problem := range sorted {
			digests[i] = store.FeedbackReportKeyDigest(problem)
		}
		sum := sha256.Sum256([]byte(strings.Join(digests, ",")))
		key += ":" + hex.EncodeToString(sum[:])
	}
	env.worker.enqueue(feedbackJob{key: key, workspace: workspace, fixChecks: request, env: env})
}

// checkReportedFixes asks for the fix checks of the reports a
// report request stored or updated, by their problem keys. The route calls it
// only after its answer is written and flushed, so the route answers before
// any check runs and before any forge call.
func (env feedbackJobEnv) checkReportedFixes(workspace string, batch store.FeedbackReportBatch) {
	keys := make([]string, 0, len(batch.Entries))
	for _, entry := range batch.Entries {
		keys = append(keys, entry.Key)
	}
	env.checkDueFixes(workspace, batch.EnvironmentID, keys)
}

// checkFix queues the fix check of one report with this environment. The job
// is deduplicated by report: a report whose check is queued or running is not
// queued again.
func (env feedbackJobEnv) checkFix(workspace, reportID, fixTaskID string) {
	if env.worker == nil || reportID == "" || fixTaskID == "" {
		return
	}
	env.worker.enqueue(feedbackJob{key: "fix-check:" + workspace + ":" + reportID, workspace: workspace,
		fixCheck: &feedbackFixCheckRequest{reportID: reportID, fixTaskID: fixTaskID}, env: env})
}

func logFeedbackFixCheck(workspace, environmentID, reportID, outcome, step string, err error) {
	if err != nil {
		log.Printf("feedback_fix_check workspace=%s environment_id=%s report_id=%s outcome=%s step=%s class=%s", workspace, environmentID, reportID, outcome, step, feedbackReportErrorClass(err))
		return
	}
	log.Printf("feedback_fix_check workspace=%s environment_id=%s report_id=%s outcome=%s step=%s", workspace, environmentID, reportID, outcome, step)
}

// runFeedbackFixChecks reads the environment's due reports at one clock read
// and queues the fix check of each that the request names. A read that fails
// is logged and queues nothing; a later entry, signal, act, or read asks
// again.
func runFeedbackFixChecks(ctx context.Context, job feedbackJob) {
	backend, ok := job.env.store.(store.ReportStore)
	if !ok || job.env.worker == nil || job.fixChecks.environmentID == "" {
		return
	}
	// A report request selects only the reports of its own keys in the
	// store, before any merge fact is read. Only an accepted watcher signal
	// selects the whole environment.
	query := store.FeedbackFixCheckDueQuery{EnvironmentID: job.fixChecks.environmentID, Keys: job.fixChecks.keys, WholeEnvironment: job.fixChecks.keys == nil, Now: job.env.clock()}
	if !query.WholeEnvironment && len(query.Keys) == 0 {
		return
	}
	due, err := backend.ListDueFeedbackFixChecks(ctx, query)
	if err != nil {
		logFeedbackFixCheck(job.workspace, job.fixChecks.environmentID, "", "failed", "due", err)
		return
	}
	for _, report := range due {
		job.env.checkFix(job.workspace, report.ID, report.FixTaskID)
	}
}

// feedbackFixResult is how one fix check attempt ended: an answer or a
// reason to save, with a retry time GitHub stated, or nothing to save.
// waiting names why nothing is saved, for the log line.
type feedbackFixResult struct {
	answer  string
	reason  string
	retryAt *time.Time
	waiting string
}

func (r feedbackFixResult) saves() bool { return r.answer != "" || r.reason != "" }

// feedbackFixCheck is one claimed fix check.
type feedbackFixCheck struct {
	job      feedbackJob
	reports  store.ReportStore
	feedback store.FeedbackStore
	report   store.FeedbackReport
	merge    store.FeedbackMergedTask
	forge    *feedbackAttemptForge
	// ready is set once the forge proved it can start a request.
	ready bool
	step  string
}

// runFeedbackFixCheck runs one fix check of one report. It reads the fix
// task's merge facts by ID first: a task that is not merged, or whose latest
// merge event holds no full commit ID, ends the attempt with nothing claimed,
// read from GitHub, or written. It then claims the check in the store, at
// most once a minute for the report and only while the check is due. It
// resolves the latest entry's stated values with attempt-local progress,
// never with the linking work's stored progress, and compares the resolved
// commit with the merge commit in the merge event's GitHub repository. The
// answer or reason is saved under the report write lock only while the
// report and the merge still hold what the attempt began with.
func runFeedbackFixCheck(ctx context.Context, job feedbackJob) {
	reportStore, ok := job.env.store.(store.ReportStore)
	feedbackStore, isFeedback := job.env.store.(store.FeedbackStore)
	if !ok || !isFeedback {
		return
	}
	request := job.fixCheck
	merged, err := feedbackStore.ListFeedbackMergedTasks(ctx, store.FeedbackMergedTaskQuery{TaskIDs: []string{request.fixTaskID}})
	if err != nil {
		logFeedbackFixCheck(job.workspace, "", request.reportID, "failed", "merged", err)
		return
	}
	var merge store.FeedbackMergedTask
	found := false
	for _, task := range merged {
		if task.TaskID == request.fixTaskID {
			merge, found = task, true
		}
	}
	if !found || !store.FeedbackCommitID(merge.MergeCommit) {
		return
	}
	// The claim time is the job clock read when the claim is taken. The
	// store adds its wait for the report write lock.
	report, claimed, err := reportStore.ClaimFeedbackFixCheck(ctx, store.FeedbackFixCheckClaim{ReportID: request.reportID, FixTaskID: request.fixTaskID, MergeCommit: merge.MergeCommit, Now: job.env.clock()})
	if err != nil {
		logFeedbackFixCheck(job.workspace, "", request.reportID, "failed", "claim", err)
		return
	}
	if !claimed {
		return
	}
	check := feedbackFixCheck{job: job, reports: reportStore, feedback: feedbackStore, report: report, merge: merge,
		forge: &feedbackAttemptForge{inner: job.env.lazyForge(job.workspace), env: job.env, workspace: job.workspace}}
	result, err := check.run(ctx)
	if err != nil {
		logFeedbackFixCheck(job.workspace, report.EnvironmentID, report.ID, "failed", check.step, err)
		return
	}
	if !result.saves() {
		logFeedbackFixCheck(job.workspace, report.EnvironmentID, report.ID, "pending:"+result.waiting, check.step, nil)
		return
	}
	// The save time is the job clock read once the outcome exists, after
	// every forge read of the attempt, never the claim's time: a reason is
	// kept for its full interval from the save. The store adds its wait for
	// the report write lock. GitHub's retry time is kept as GitHub stated it.
	save := store.FeedbackFixCheckSave{ReportID: report.ID, Latest: report.Latest, FixTaskID: report.FixTaskID, MergeCommit: merge.MergeCommit,
		Answer: result.answer, Reason: result.reason, RetryAt: result.retryAt, At: job.env.clock()}
	var applied bool
	if err := recordFeedbackReportOutcome(ctx, func(writeCtx context.Context) error {
		var err error
		applied, err = reportStore.SaveFeedbackFixCheck(writeCtx, save)
		return err
	}); err != nil {
		logFeedbackFixCheck(job.workspace, report.EnvironmentID, report.ID, "failed", "save", err)
		return
	}
	if !applied {
		logFeedbackFixCheck(job.workspace, report.EnvironmentID, report.ID, "superseded", "save", nil)
		return
	}
	logFeedbackFixCheck(job.workspace, report.EnvironmentID, report.ID, "saved", "save", nil)
}

// feedbackFixFailure is the reason a forge failure keeps, with the retry
// time GitHub stated, and false when the failure stores nothing: a read the
// hold refused before it was sent, or a job whose time ran out.
func feedbackFixFailure(ctx context.Context, err error) (feedbackFixResult, bool) {
	switch {
	case errors.Is(err, errFeedbackForgeHeld):
		return feedbackFixResult{waiting: string(github.ForgeRateLimited)}, false
	case ctx.Err() != nil, errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return feedbackFixResult{waiting: "timeout"}, false
	case errors.Is(err, feedback.ErrNoGitHubApp):
		return feedbackFixResult{reason: store.FeedbackReasonNoGitHubApp}, true
	}
	category := github.ErrorCategory(github.CategorizeError(err))
	if category == "" {
		category = github.ForgeRequest
	}
	result := feedbackFixResult{reason: string(category)}
	if retryAt := github.StatedRetryAt(err); !retryAt.IsZero() {
		at := retryAt.UTC()
		result.retryAt = &at
	}
	return result, true
}

// prepare proves, once, that the forge can start a request: no hold is
// ahead and the installation token is at hand. It runs before the first
// admission, so a forge that cannot start charges nothing.
func (c *feedbackFixCheck) prepare(ctx context.Context) (feedbackFixResult, bool) {
	if c.ready {
		return feedbackFixResult{}, true
	}
	if err := c.forge.Ready(ctx); err != nil {
		result, _ := feedbackFixFailure(ctx, err)
		return result, false
	}
	c.ready = true
	return feedbackFixResult{}, true
}

// admit admits one read against the workspace allowance at the time it
// starts. ok is false when the allowance, or an earlier admission of the same
// read that still holds its lease, refuses it.
func (c *feedbackFixCheck) admit(ctx context.Context, key store.FeedbackComparisonKey) (bool, error) {
	admitted, err := c.feedback.AdmitFeedbackComparisons(ctx, []store.FeedbackComparisonKey{key}, c.job.env.clock(), 1)
	return len(admitted) > 0, err
}

// run works out the attempt's result. A store failure is an error; every
// forge outcome is a result.
func (c *feedbackFixCheck) run(ctx context.Context) (feedbackFixResult, error) {
	c.step = "load"
	report := c.report
	if !store.FeedbackFixStated(report.Latest) {
		return feedbackFixResult{waiting: store.FeedbackFixReasonNoCommit}, nil
	}
	environment, found, err := feedbackReportEnvironment(ctx, c.job.env.store, report.EnvironmentID)
	if err != nil {
		return feedbackFixResult{}, err
	}
	if !found {
		return feedbackFixResult{}, store.ErrNotFound
	}
	repositories, err := feedbackRepositories(ctx, c.job.env.store)
	if err != nil {
		return feedbackFixResult{}, err
	}
	c.step = "resolve"
	slug, commit, result, err := c.resolve(ctx, environment, repositories)
	if err != nil || commit == "" {
		return result, err
	}
	// The commit counts only in the GitHub repository the fix task's latest
	// merge event records. An event that records none proves no repository.
	if c.merge.GitHubRepository == "" || slug != c.merge.GitHubRepository {
		return feedbackFixResult{reason: store.FeedbackFixReasonOtherRepository}, nil
	}
	if commit == c.merge.MergeCommit {
		return feedbackFixResult{answer: store.FeedbackFixContains}, nil
	}
	c.step = "compare"
	return c.compare(ctx, slug, commit)
}

// resolve resolves the latest entry's stated repository, commit, and version
// with the rules of component-production-feedback invariant 7, as linking
// resolves the first entry, from attempt-local progress. It answers the
// GitHub slug and the full commit, or a result without a commit.
func (c *feedbackFixCheck) resolve(ctx context.Context, environment store.Environment, repositories []feedback.Repository) (string, string, feedbackFixResult, error) {
	latest := c.report.Latest
	request := feedback.ResolveRequest{Version: store.FeedbackVersion{Repository: latest.Repository, Commit: latest.Commit, Version: latest.Version},
		Service: c.report.Service, Rule: environment.VersionRule, Repositories: repositories}
	progress := store.FeedbackLineProgress{}
	plan := reports.PlanResolve(request, &progress)
	// failure is the failure of a candidate read that was sent. Once a read
	// was sent, its outcome is what the attempt ends with unless a later
	// read of this attempt decides resolving: no later refusal, hold, store
	// failure, or timeout replaces or drops it.
	var failure *feedbackFixResult
	ended := func(result feedbackFixResult) feedbackFixResult {
		if failure != nil {
			return *failure
		}
		return result
	}
	if plan.Final == nil {
		stated := store.FeedbackFixStatedDigest(latest)
		for _, candidate := range plan.Reads {
			if result, ok := c.prepare(ctx); !ok {
				return "", "", ended(result), nil
			}
			slug := reports.CandidateSlug(candidate)
			admitted, err := c.admit(ctx, store.FeedbackComparisonKey{Repository: slug, Head: feedbackFixResolvePrefix + c.report.ID + ":" + stated})
			if err != nil {
				if failure != nil {
					logFeedbackFixCheck(c.job.workspace, c.report.EnvironmentID, c.report.ID, "pending", "admit", err)
					return "", "", *failure, nil
				}
				return "", "", feedbackFixResult{}, err
			}
			if !admitted {
				return "", "", ended(feedbackFixResult{waiting: feedbackWaitingAllowance}), nil
			}
			commit, err := c.forge.ReadCommit(ctx, slug, plan.Ref)
			answer, definitive := reports.CandidateAnswer(plan.Prefix, commit, err)
			if !definitive {
				outcome, stores := feedbackFixFailure(ctx, err)
				if !stores {
					return "", "", ended(outcome), nil
				}
				// A rate limit ends the attempt at once with its category and
				// GitHub's retry time. feedbackAttemptForge set the
				// workspace hold when the read returned, before any store
				// call, so no further candidate is admitted or sent.
				if outcome.reason == string(github.ForgeRateLimited) {
					return "", "", outcome, nil
				}
				// Any other failure: the one with the latest retry time
				// decides, as feedback.Resolve keeps it.
				if failure == nil || laterFixRetry(outcome.retryAt, failure.retryAt) {
					failure = &outcome
				}
				continue
			}
			step := plan.Step(candidate, answer)
			if progress, _, err = store.ApplyFeedbackLineStep(&progress, step); err != nil {
				return "", "", feedbackFixResult{}, err
			}
			if next := reports.PlanResolve(request, &progress); next.Final != nil {
				break
			}
		}
		plan = reports.PlanResolve(request, &progress)
	}
	switch {
	case plan.Final == nil && failure != nil:
		return "", "", *failure, nil
	case plan.Final == nil:
		return "", "", feedbackFixResult{waiting: store.FeedbackReasonPending}, nil
	case plan.Final.Unresolved != "":
		return "", "", feedbackFixResult{reason: plan.Final.Unresolved}, nil
	}
	return plan.Final.Slug, plan.Final.Commit, feedbackFixResult{}, nil
}

// laterFixRetry reports whether retry time a is later than b; no time is
// earlier than any time.
func laterFixRetry(a, b *time.Time) bool {
	return a != nil && (b == nil || a.After(*b))
}

// compare answers from GitHub's comparison of the merge commit, as base,
// with the resolved commit, as head, in the merge event's repository. A
// stored comparison is used first. A missing one is admitted and read in
// this attempt and stored once it is definitive. A comparison GitHub cannot
// answer because a commit is missing is definitive only when an admitted read
// of the merge commit proves it absent. ahead and identical contain the fix,
// and every other answer does not.
func (c *feedbackFixCheck) compare(ctx context.Context, slug, commit string) (feedbackFixResult, error) {
	key := store.FeedbackComparisonKey{Repository: slug, Base: c.merge.MergeCommit, Head: commit}
	stored, err := c.feedback.ListFeedbackComparisons(ctx, []store.FeedbackComparisonKey{key})
	if err != nil {
		return feedbackFixResult{}, err
	}
	for _, comparison := range stored {
		// A stored comparison is used only with one of the comparison
		// statuses. Any other stored value proves nothing, and GitHub is
		// read as if none were stored.
		if comparison.FeedbackComparisonKey == key {
			if checked, err := store.NormalizeFeedbackComparison(comparison); err == nil {
				return feedbackFixAnswer(checked), nil
			}
		}
	}
	if result, ok := c.prepare(ctx); !ok {
		return result, nil
	}
	admitted, err := c.admit(ctx, key)
	if err != nil {
		return feedbackFixResult{}, err
	}
	if !admitted {
		return feedbackFixResult{waiting: feedbackWaitingAllowance}, nil
	}
	answer, err := c.forge.Compare(ctx, slug, c.merge.MergeCommit, commit, 0)
	status := answer.Status
	if err != nil {
		// The comparison was sent, so its outcome is what the attempt ends
		// with unless the merge commit read below proves the commit
		// missing. feedbackAttemptForge set the workspace hold on a rate
		// limit when the comparison returned, before any store call.
		compared, _ := feedbackFixFailure(ctx, err)
		if github.HTTPStatus(err) != http.StatusNotFound || errors.Is(err, errFeedbackForgeHeld) {
			return compared, nil
		}
		admitted, admitErr := c.admit(ctx, store.FeedbackComparisonKey{Repository: slug, Head: feedbackFixBasePrefix + c.merge.MergeCommit})
		if admitErr != nil {
			logFeedbackFixCheck(c.job.workspace, c.report.EnvironmentID, c.report.ID, "pending", "admit", admitErr)
			return compared, nil
		}
		if !admitted {
			return compared, nil
		}
		_, readErr := c.forge.ReadCommit(ctx, slug, c.merge.MergeCommit)
		if !errors.Is(readErr, github.ErrCommitNotFound) {
			if readErr == nil {
				// The merge commit exists, so the 404 proves nothing about
				// the pair: the failure of the comparison is kept.
				return compared, nil
			}
			// A merge commit read that was sent ends the attempt with its
			// own failure, a rate limit included. One that the hold refused
			// or that ran out of time was not sent, and the comparison's
			// failure stays.
			if read, stores := feedbackFixFailure(ctx, readErr); stores {
				return read, nil
			}
			return compared, nil
		}
		status = store.FeedbackCompareMissing
	}
	comparison, normalizeErr := store.NormalizeFeedbackComparison(store.FeedbackComparison{FeedbackComparisonKey: key, Status: status, ComparedAt: c.job.env.clock()})
	if normalizeErr != nil {
		// An answer GitHub gave that is not one of the comparison statuses
		// proves nothing.
		return feedbackFixResult{reason: string(github.ForgeResponse)}, nil
	}
	// GitHub's answer is what the attempt ends with. A failed write of the
	// shared comparison record is logged and does not drop the answer.
	if err := recordFeedbackReportOutcome(ctx, func(writeCtx context.Context) error {
		return c.feedback.RecordFeedbackComparisons(writeCtx, []store.FeedbackComparison{comparison})
	}); err != nil {
		logFeedbackFixCheck(c.job.workspace, c.report.EnvironmentID, c.report.ID, "pending", "record_comparison", err)
	}
	return feedbackFixAnswer(comparison), nil
}

func feedbackFixAnswer(comparison store.FeedbackComparison) feedbackFixResult {
	if comparison.Contains() {
		return feedbackFixResult{answer: store.FeedbackFixContains}
	}
	return feedbackFixResult{answer: store.FeedbackFixDoesNotContain}
}

// feedbackFixAsk is one fix check a read asks for.
type feedbackFixAsk struct {
	reportID  string
	fixTaskID string
}

// feedbackFixView is the fix status of each report of one answer, the live
// status answers that storage lacks, and the fix checks that are due, all
// worked out at the answer's one read clock.
type feedbackFixView struct {
	statuses map[string]*reports.FixStatus
	missing  feedback.Missing
	asks     []feedbackFixAsk
	// missingByReport is the part of missing that each report's own
	// environment lacks, so a view can be narrowed to the reports a page
	// serves (only).
	missingByReport map[string]feedback.Missing
}

// only narrows the view's asks and missing answers to the given reports,
// such as the admitted page of a fresh MCP read. It reads nothing.
func (v feedbackFixView) only(reportIDs map[string]bool) feedbackFixView {
	out := feedbackFixView{statuses: v.statuses, missingByReport: map[string]feedback.Missing{}}
	for _, ask := range v.asks {
		if reportIDs[ask.reportID] {
			out.asks = append(out.asks, ask)
		}
	}
	for id, missing := range v.missingByReport {
		if !reportIDs[id] {
			continue
		}
		out.missingByReport[id] = missing
		out.missing.Comparisons = append(out.missing.Comparisons, missing.Comparisons...)
		out.missing.Branches = append(out.missing.Branches, missing.Branches...)
	}
	return out
}

// loadFeedbackFixView works out the fix status of each report from stored
// records with a fixed number of store reads, whatever the number of
// reports: one read of the merge facts of the distinct fix tasks, by ID, and
// one load of the live-status inputs for the environments of the reports
// whose fix task is merged with a full merge commit. Each status is derived
// from the inputs of its own environment alone, so a missing answer in one
// environment leaves no other report pending. It reads nothing from GitHub
// and asks for nothing: the caller asks for the missing answers and the due
// checks of the reports it serves (component-feedback-reports invariants 21,
// 30, and 31; component-production-feedback invariant 20).
func (s *Server) loadFeedbackFixView(ctx context.Context, reportList []store.FeedbackReport, now time.Time) (feedbackFixView, error) {
	view := feedbackFixView{statuses: map[string]*reports.FixStatus{}, missingByReport: map[string]feedback.Missing{}}
	ids := store.FeedbackFixTaskIDs(reportList)
	if len(ids) == 0 {
		return view, nil
	}
	backend, ok := s.Store.(store.FeedbackStore)
	if !ok {
		for _, report := range reportList {
			view.statuses[report.ID] = reports.DeriveFixStatus(reports.FixStatusInput{Report: report})
		}
		return view, nil
	}
	if s.feedbackFixReads != nil {
		s.feedbackFixReads("merged")
	}
	merged, err := backend.ListFeedbackMergedTasks(ctx, store.FeedbackMergedTaskQuery{TaskIDs: ids})
	if err != nil {
		return feedbackFixView{}, err
	}
	byTask := map[string]store.FeedbackMergedTask{}
	for _, task := range merged {
		byTask[task.TaskID] = task
	}
	environmentIDs, live := []string{}, []store.FeedbackMergedTask{}
	for _, report := range reportList {
		task, ok := byTask[report.FixTaskID]
		// A reply message has no environment, so no live status is loaded
		// for it (component-feedback-reports invariant 37).
		if !ok || !store.FeedbackCommitID(task.MergeCommit) || report.IsReplyMessage() {
			continue
		}
		if !slices.Contains(environmentIDs, report.EnvironmentID) {
			environmentIDs = append(environmentIDs, report.EnvironmentID)
		}
		if !slices.ContainsFunc(live, func(held store.FeedbackMergedTask) bool { return held.TaskID == task.TaskID }) {
			live = append(live, task)
		}
	}
	inputs, haveInputs, err := s.feedbackFixInputs(ctx, environmentIDs, live, now)
	if err != nil {
		return feedbackFixView{}, err
	}
	for _, report := range reportList {
		if report.FixTaskID == "" {
			continue
		}
		task, isMerged := byTask[report.FixTaskID]
		in := reports.FixStatusInput{Report: report, Merged: isMerged}
		// A reply message takes only the merge fact: no live status, no
		// kept answer, and no fix check (invariant 37).
		if isMerged && store.FeedbackCommitID(task.MergeCommit) && !report.IsReplyMessage() {
			if haveInputs {
				statuses, pending, missing := feedback.TaskStatuses(feedbackFixEnvironmentInputs(inputs, report.EnvironmentID), task)
				if len(statuses) > 0 {
					in.Live = &statuses[0]
				}
				in.LivePending = pending
				view.missing.Comparisons = append(view.missing.Comparisons, missing.Comparisons...)
				view.missing.Branches = append(view.missing.Branches, missing.Branches...)
				view.missingByReport[report.ID] = missing
			}
			if entry, kept := store.FeedbackFixLookup(report, task.MergeCommit, now); kept {
				in.Check = &entry
			}
			if store.FeedbackFixCheckDue(report, task.MergeCommit, now) {
				view.asks = append(view.asks, feedbackFixAsk{reportID: report.ID, fixTaskID: report.FixTaskID})
			}
		}
		view.statuses[report.ID] = reports.DeriveFixStatus(in)
	}
	return view, nil
}

// feedbackFixInputs loads the stored live-status inputs of the environments
// once: the workspace's environments, archived ones included, the newest
// signals, running versions, deploys, and resolutions of the named
// environments, the configured repositories, the branch heads, and the
// stored comparisons a derivation for the tasks can read. ok is false when
// no environment is named or the store keeps no environments, so no status
// is derived.
func (s *Server) feedbackFixInputs(ctx context.Context, environmentIDs []string, tasks []store.FeedbackMergedTask, now time.Time) (feedback.Inputs, bool, error) {
	backend, isFeedback := s.Store.(store.FeedbackStore)
	environments, isEnvironment := s.Store.(store.EnvironmentStore)
	if !isFeedback || !isEnvironment || len(environmentIDs) == 0 {
		return feedback.Inputs{}, false, nil
	}
	if s.feedbackFixReads != nil {
		s.feedbackFixReads("inputs")
	}
	listed, err := environments.ListEnvironments(ctx, store.EnvironmentListQuery{})
	if err != nil {
		return feedback.Inputs{}, false, err
	}
	named := []store.Environment{}
	for _, environment := range listed {
		if slices.Contains(environmentIDs, environment.ID) {
			named = append(named, environment)
		}
	}
	state, err := backend.ReadFeedbackInputs(ctx, environmentIDs)
	if err != nil {
		return feedback.Inputs{}, false, err
	}
	repositories, err := feedbackRepositories(ctx, s.Store)
	if err != nil {
		return feedback.Inputs{}, false, err
	}
	slugs := make(map[string]string, len(repositories))
	for _, repository := range repositories {
		slugs[repository.Name] = repository.Slug
	}
	heads, err := backend.ListFeedbackBranchHeads(ctx)
	if err != nil {
		return feedback.Inputs{}, false, err
	}
	inputs := feedback.Inputs{Now: now, Environments: named, State: state, BranchHeads: heads, Slugs: slugs}
	if inputs.Comparisons, err = backend.ListFeedbackComparisons(ctx, feedback.RequiredComparisons(inputs, tasks)); err != nil {
		return feedback.Inputs{}, false, err
	}
	return inputs, true, nil
}

// feedbackFixEnvironmentInputs slices the loaded inputs to one environment:
// its record, signal, running versions, deploys, and resolutions. The
// comparisons, branch heads, and slugs name no environment and are kept.
func feedbackFixEnvironmentInputs(inputs feedback.Inputs, environmentID string) feedback.Inputs {
	sliced := feedback.Inputs{Now: inputs.Now, Comparisons: inputs.Comparisons, BranchHeads: inputs.BranchHeads, Slugs: inputs.Slugs,
		State: store.FeedbackInputs{Signals: map[string]store.FeedbackSignalState{}, Running: map[string][]store.FeedbackRunningVersion{}, Deploys: map[string][]store.FeedbackDeploy{}}}
	for _, environment := range inputs.Environments {
		if environment.ID == environmentID {
			sliced.Environments = append(sliced.Environments, environment)
		}
	}
	if signal, ok := inputs.State.Signals[environmentID]; ok {
		sliced.State.Signals[environmentID] = signal
	}
	if running, ok := inputs.State.Running[environmentID]; ok {
		sliced.State.Running[environmentID] = running
	}
	if deploys, ok := inputs.State.Deploys[environmentID]; ok {
		sliced.State.Deploys[environmentID] = deploys
	}
	for _, resolution := range inputs.State.Resolutions {
		if resolution.EnvironmentID == environmentID {
			sliced.State.Resolutions = append(sliced.State.Resolutions, resolution)
		}
	}
	return sliced
}

// requestFeedbackFixWork asks, for the reports a surface served, for the
// live status answers storage lacks and for each due fix check, once for each
// report. The read never waits for either.
func (s *Server) requestFeedbackFixWork(ctx context.Context, view feedbackFixView) {
	workspace, ok := store.WorkspaceFromContext(ctx)
	if !ok || workspace == "" {
		return
	}
	if view.missing.Empty() && len(view.asks) == 0 {
		return
	}
	env, accepted := s.acceptFeedbackJobs(workspace)
	if !accepted {
		return
	}
	env.requestAnswers(workspace, view.missing)
	for _, ask := range view.asks {
		if s.feedbackFixAsked != nil {
			s.feedbackFixAsked(workspace, ask.reportID)
		}
		env.checkFix(workspace, ask.reportID, ask.fixTaskID)
	}
}

// feedbackFixViewHolder carries the fix view a fresh list_feedback_reports
// read loaded for its candidate set to the hook that runs once the page is
// admitted, within one call. A snapshot follow-up reads nothing fresh, so its
// holder stays empty.
type feedbackFixViewHolder struct {
	mu   sync.Mutex
	view *feedbackFixView
}

type feedbackFixViewHolderKey struct{}

// withFeedbackFixViewHolder gives one MCP read call an empty holder.
func withFeedbackFixViewHolder(ctx context.Context) context.Context {
	return context.WithValue(ctx, feedbackFixViewHolderKey{}, &feedbackFixViewHolder{})
}

// keepFeedbackFixView keeps the view of a fresh read in the call's holder.
func keepFeedbackFixView(ctx context.Context, view feedbackFixView) {
	if holder, ok := ctx.Value(feedbackFixViewHolderKey{}).(*feedbackFixViewHolder); ok {
		holder.mu.Lock()
		defer holder.mu.Unlock()
		holder.view = &view
	}
}

// keptFeedbackFixView answers the view a fresh read of this call kept.
func keptFeedbackFixView(ctx context.Context) (feedbackFixView, bool) {
	holder, ok := ctx.Value(feedbackFixViewHolderKey{}).(*feedbackFixViewHolder)
	if !ok {
		return feedbackFixView{}, false
	}
	holder.mu.Lock()
	defer holder.mu.Unlock()
	if holder.view == nil {
		return feedbackFixView{}, false
	}
	return *holder.view, true
}

// requestServedMCPFixWork asks for the fix work of an admitted
// list_feedback_reports page, for the page's reports that carry a fix status
// and no other. A fresh read reuses the view it loaded for its candidate
// set, narrowed to the admitted IDs, so one answer loads the merge facts and
// the live inputs once. A snapshot follow-up serves cached items, so it reads
// the page's current records in one workspace-scoped batch. A refused read,
// and a report outside the page, ask for nothing.
func (s *Server) requestServedMCPFixWork(ctx context.Context, items []json.RawMessage) {
	backend, ok := s.Store.(store.ReportStore)
	if !ok {
		return
	}
	ids := []string{}
	for _, item := range items {
		var served struct {
			ID        string          `json:"id"`
			FixStatus json.RawMessage `json:"fix_status"`
		}
		if json.Unmarshal(item, &served) == nil && served.ID != "" && len(served.FixStatus) > 0 && string(served.FixStatus) != "null" {
			ids = append(ids, served.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if fresh, kept := keptFeedbackFixView(ctx); kept {
		admitted := map[string]bool{}
		for _, id := range ids {
			admitted[id] = true
		}
		s.requestFeedbackFixWork(ctx, fresh.only(admitted))
		return
	}
	listed, details, err := backend.ReadFeedbackReports(s.feedbackReadContext(ctx), ids)
	if err != nil {
		logFeedbackFixCheck(feedbackFixWorkspace(ctx), "", "", "failed", "mcp_page", err)
		return
	}
	now := details.ReadAt
	if now.IsZero() {
		now = s.feedbackNow()
	}
	view, err := s.loadFeedbackFixView(ctx, listed, now)
	if err != nil {
		logFeedbackFixCheck(feedbackFixWorkspace(ctx), "", "", "failed", "mcp_page", err)
		return
	}
	s.requestFeedbackFixWork(ctx, view)
}

// feedbackFixWorkspace is the context's workspace for a log line, or "".
func feedbackFixWorkspace(ctx context.Context) string {
	workspace, _ := store.WorkspaceFromContext(ctx)
	return workspace
}
