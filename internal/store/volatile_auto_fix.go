package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ AutoFixStore = (*volatileMemory)(nil)

// memoryAutoFixRows buffers every write but the task's, which the task store
// checks whole before it writes. flush then stores the buffer, so a refused act
// leaves nothing behind.
type memoryAutoFixRows struct {
	m         *volatileMemory
	ctx       context.Context
	workspace string
	scope     memoryScopedKey
	key       string
	report    FeedbackReport
	attempts  []AutoFixAttempt
	saved     *FeedbackReport
	events    []core.Event
}

func (m *volatileMemory) autoFixRowsLocked(ctx context.Context, reportID string) (*memoryAutoFixRows, error) {
	workspace := workspaceOrDefault(ctx, "")
	scope, key, report, found := m.feedbackReportLocked(workspace, reportID)
	if !found {
		return nil, fmt.Errorf("%w: feedback report %s", ErrNotFound, reportID)
	}
	return &memoryAutoFixRows{m: m, ctx: ctx, workspace: workspace, scope: scope, key: key, report: cloneFeedbackReport(report),
		attempts: slices.Clone(m.feedbackReportState.autoFixAttempts[memoryScopedKey{workspace: workspace, id: reportID}])}, nil
}

func (r *memoryAutoFixRows) flush() {
	if r.saved != nil {
		r.m.feedbackReportState.reports[r.scope][r.key] = cloneFeedbackReport(*r.saved)
	}
	r.m.feedbackReportState.autoFixAttempts[memoryScopedKey{workspace: r.workspace, id: r.report.ID}] = r.attempts
	for _, event := range r.events {
		r.m.appendEventLocked(r.ctx, event)
	}
}

func (r *memoryAutoFixRows) Report() FeedbackReport { return cloneFeedbackReport(r.report) }

func (r *memoryAutoFixRows) Attempts() ([]AutoFixAttempt, error) {
	return slices.Clone(r.attempts), nil
}

func (r *memoryAutoFixRows) Task(id string) (AutoFixTask, error) {
	task, ok := r.m.tasks[id]
	if !ok || task.Workspace != r.workspace {
		return AutoFixTask{}, nil
	}
	return AutoFixTask{Exists: true, State: task.State, SupersededBy: task.SupersededBy}, nil
}

func (r *memoryAutoFixRows) FixMerge(taskID string) (bool, string, error) {
	merged, commit := r.m.feedbackFixMergeLocked(r.workspace, taskID)
	return merged, commit, nil
}

func (r *memoryAutoFixRows) Environment(id string) (Environment, bool, error) {
	environment, ok := r.m.environmentState.environments[memoryScopedKey{workspace: r.workspace, id: id}]
	return environment, ok, nil
}

func (r *memoryAutoFixRows) Settings() (int64, map[string]bool, error) {
	repositories, err := r.m.environmentRepositoriesLocked(r.workspace)
	return r.m.workspaces[r.workspace].ConfigVersion, repositories, err
}

func (r *memoryAutoFixRows) CreateTask(ctx context.Context, task core.Task) error {
	return r.m.createTaskWithContextLocked(ctx, task, nil, TaskContextInput{}, nil)
}

func (r *memoryAutoFixRows) SaveAttempt(attempt AutoFixAttempt) error {
	for i := range r.attempts {
		if r.attempts[i].Occurrence == attempt.Occurrence {
			r.attempts[i] = attempt
			return nil
		}
	}
	r.attempts = append(r.attempts, attempt)
	return nil
}

func (r *memoryAutoFixRows) SaveReport(report FeedbackReport) error {
	r.saved = &report
	return nil
}

func (r *memoryAutoFixRows) AppendAutoFixEvent(event core.Event) error {
	r.events = append(r.events, event)
	return nil
}

// ListDueAutoFixes implements AutoFixStore.
func (m *volatileMemory) ListDueAutoFixes(ctx context.Context, now time.Time, limit int) ([]AutoFixCandidate, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	due := []FeedbackReport{}
	for scope, reports := range m.feedbackReportState.reports {
		if scope.workspace != workspace {
			continue
		}
		for _, report := range reports {
			if report.AutoFix.pending() && report.AutoFix.NextAt != nil && !report.AutoFix.NextAt.After(now) {
				due = append(due, report)
			}
		}
	}
	slices.SortFunc(due, func(a, b FeedbackReport) int {
		return cmp.Or(a.AutoFix.NextAt.Compare(*b.AutoFix.NextAt), cmp.Compare(a.ID, b.ID))
	})
	candidates := []AutoFixCandidate{}
	for _, report := range due[:min(limit, len(due))] {
		candidates = append(candidates, AutoFixCandidate{ReportID: report.ID, EnvironmentID: report.EnvironmentID, Key: report.Key, Occurrence: report.AutoFix.Occurrence, Repository: report.AutoFix.Repository})
	}
	return candidates, nil
}

// ListEndedAutoFixReports implements AutoFixStore.
func (m *volatileMemory) ListEndedAutoFixReports(ctx context.Context, limit int) ([]string, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	ended := []AutoFixAttempt{}
	for key, attempts := range m.feedbackReportState.autoFixAttempts {
		_, _, report, found := m.feedbackReportLocked(workspace, key.id)
		if key.workspace != workspace || !found {
			continue
		}
		for _, attempt := range attempts {
			task := m.tasks[attempt.TaskID]
			returned := task.State == core.TaskMerged && report.FixTaskID == attempt.TaskID && report.CameBackAt != nil
			if attempt.Outcome == "" && (task.State == core.TaskClosed || returned) {
				ended = append(ended, attempt)
				break
			}
		}
	}
	slices.SortFunc(ended, func(a, b AutoFixAttempt) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ReportID, b.ReportID))
	})
	ids := []string{}
	for _, attempt := range ended[:min(limit, len(ended))] {
		ids = append(ids, attempt.ReportID)
	}
	return ids, nil
}

// SettleAutoFixes implements AutoFixStore.
func (m *volatileMemory) SettleAutoFixes(ctx context.Context, reportID string, now time.Time) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.autoFixRowsLocked(ctx, reportID)
	if err != nil {
		return false, err
	}
	changed, err := SettleAutoFixes(rows, now)
	if err == nil && changed {
		rows.flush()
	}
	return changed, err
}

// FileAutoFix implements AutoFixStore.
func (m *volatileMemory) FileAutoFix(ctx context.Context, filing AutoFixFiling) (string, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	if err := CheckAutoFixFiling(actor, workspaceOrDefault(ctx, ""), filing); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.autoFixRowsLocked(ctx, filing.ReportID)
	if err != nil {
		return "", err
	}
	result, err := FileAutoFix(ctx, rows, filing)
	if err != nil {
		return "", err
	}
	rows.flush()
	return result, nil
}

// DeferAutoFix implements AutoFixStore.
func (m *volatileMemory) DeferAutoFix(ctx context.Context, reportID string, occurrence int64, next time.Time) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	scope, key, report, found := m.feedbackReportLocked(workspaceOrDefault(ctx, ""), reportID)
	if !found || !report.AutoFix.pending() || report.AutoFix.Occurrence != occurrence {
		return nil
	}
	at := EnvironmentTime(next)
	report.AutoFix.NextAt = &at
	m.feedbackReportState.reports[scope][key] = report
	return nil
}

// ListAutoFixAttempts implements AutoFixStore.
func (m *volatileMemory) ListAutoFixAttempts(ctx context.Context, reportID string) ([]AutoFixAttempt, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]AutoFixAttempt{}, m.feedbackReportState.autoFixAttempts[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: reportID}]...), nil
}

// NextDeadline adds the queued automatic fixes to the deadlines of the task
// store.
func (m *volatileMemory) NextDeadline(ctx context.Context, after time.Time) (time.Time, bool, error) {
	earliest, _, err := m.memory.NextDeadline(ctx, after)
	if err != nil {
		return time.Time{}, false, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	for scope, reports := range m.feedbackReportState.reports {
		if workspace != "" && scope.workspace != workspace {
			continue
		}
		for _, report := range reports {
			next := report.AutoFix.NextAt
			if report.AutoFix.pending() && next != nil && next.After(after) && (earliest.IsZero() || next.Before(earliest)) {
				earliest = *next
			}
		}
	}
	return earliest, !earliest.IsZero(), nil
}
