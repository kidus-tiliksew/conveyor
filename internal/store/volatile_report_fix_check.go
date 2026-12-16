package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ ReportFixCheckStore = (*volatileMemory)(nil)

// feedbackFixMergeLocked answers whether a task of the workspace is merged
// and the commit of its latest merge.confirmed or merge.reconciled event,
// under the held mutex, as ListFeedbackMergedTasks chooses it: the latest
// event wins before its commit is checked, and its merge_commit_sha member is
// decoded once by the shared decoder (component-production-feedback
// invariant 26).
func (m *volatileMemory) feedbackFixMergeLocked(workspace, taskID string) (bool, string) {
	task, ok := m.tasks[taskID]
	if !ok || task.Workspace != workspace || task.State != core.TaskMerged {
		return false, ""
	}
	var latest core.Event
	found := false
	for _, event := range m.events[taskID] {
		if event.Kind != "merge.confirmed" && event.Kind != "merge.reconciled" {
			continue
		}
		if !found || TaskEventBefore(latest, event) {
			latest, found = event, true
		}
	}
	if !found {
		return true, ""
	}
	var payload struct {
		MergeCommitSHA json.RawMessage `json:"merge_commit_sha"`
	}
	_ = json.Unmarshal(latest.Payload, &payload)
	return true, FeedbackMergeCommitJSON(string(payload.MergeCommitSHA))
}

// ClaimFeedbackFixCheck implements ReportFixCheckStore. The memory write
// mutex is the report write lock.
func (m *volatileMemory) ClaimFeedbackFixCheck(ctx context.Context, claim FeedbackFixCheckClaim) (FeedbackReport, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return FeedbackReport{}, false, err
	}
	workspace := workspaceOrDefault(ctx, "")
	waited := m.feedbackFixWaitStart()
	m.mu.Lock()
	defer m.mu.Unlock()
	// The claim decides and records at the moment it holds the lock.
	claim.Now = FeedbackFixLockedTime(claim.Now, waited)
	scope, key, report, found := m.feedbackReportLocked(workspace, claim.ReportID)
	if !found {
		return FeedbackReport{}, false, fmt.Errorf("%w: feedback report %s", ErrNotFound, claim.ReportID)
	}
	report = cloneFeedbackReport(report)
	if !FeedbackFixCheckClaimable(report, claim) {
		return report, false, nil
	}
	next := FeedbackFixCheckNextAttempt(claim.Now)
	report.FixCheckNextAttemptAt = &next
	m.feedbackReportState.reports[scope][key] = cloneFeedbackReport(report)
	return cloneFeedbackReport(report), true, nil
}

// SaveFeedbackFixCheck implements ReportFixCheckStore. The guard, the merge
// read, the merge, and the return rule run under the mutex before the write.
func (m *volatileMemory) SaveFeedbackFixCheck(ctx context.Context, save FeedbackFixCheckSave) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	entry, err := NormalizeFeedbackFixCheckSave(save)
	if err != nil {
		return false, err
	}
	workspace := workspaceOrDefault(ctx, "")
	waited := m.feedbackFixWaitStart()
	m.mu.Lock()
	defer m.mu.Unlock()
	// The save records and drops expired reasons at the moment it holds
	// the lock.
	at := FeedbackFixLockedTime(save.At, waited)
	entry.At = FeedbackFixEntryTime(at)
	scope, key, report, found := m.feedbackReportLocked(workspace, save.ReportID)
	if !found {
		return false, fmt.Errorf("%w: feedback report %s", ErrNotFound, save.ReportID)
	}
	report = cloneFeedbackReport(report)
	merged, commit := m.feedbackFixMergeLocked(workspace, report.FixTaskID)
	write := PlanFeedbackFixCheckSave(report, save, entry, merged, commit, at)
	if !write.Applied {
		return false, nil
	}
	if write.Changed || write.Returned {
		m.feedbackReportState.reports[scope][key] = cloneFeedbackReport(write.Report)
	}
	// A return appends its one event under the same mutex
	// (component-feedback-reports invariant 32).
	if write.Returned {
		m.appendEventLocked(ctx, write.Event)
	}
	return true, nil
}

// ListDueFeedbackFixChecks implements ReportFixCheckStore. A keyed query
// reads only the reports of its keys from the environment's map.
func (m *volatileMemory) ListDueFeedbackFixChecks(ctx context.Context, query FeedbackFixCheckDueQuery) ([]FeedbackReport, error) {
	if _, err := NormalizeFeedbackFixCheckDueQuery(query); err != nil {
		return nil, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	stored := m.feedbackReportState.reports[memoryScopedKey{workspace: workspace, id: query.EnvironmentID}]
	selected := []FeedbackReport{}
	if query.WholeEnvironment {
		for _, report := range stored {
			selected = append(selected, report)
		}
	} else {
		for _, key := range query.Keys {
			if report, ok := stored[key]; ok && !slices.ContainsFunc(selected, func(held FeedbackReport) bool { return held.ID == report.ID }) {
				selected = append(selected, report)
			}
		}
	}
	candidates := []FeedbackReport{}
	for _, report := range selected {
		if report.FixTaskID != "" && (report.FixCheckNextAttemptAt == nil || !query.Now.Before(*report.FixCheckNextAttemptAt)) {
			candidates = append(candidates, cloneFeedbackReport(report))
		}
	}
	merged := []FeedbackMergedTask{}
	for _, taskID := range FeedbackFixTaskIDs(candidates) {
		if ok, commit := m.feedbackFixMergeLocked(workspace, taskID); ok {
			merged = append(merged, FeedbackMergedTask{TaskID: taskID, MergeCommit: commit})
		}
	}
	return DueFeedbackFixChecks(candidates, merged, query.Now), nil
}
