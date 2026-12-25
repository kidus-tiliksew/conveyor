package main

import (
	"context"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// monitorTasks is the list of a repository's tasks that one monitor read loads.
// The read matches observed pull requests and recorded merges against the same
// list. It belongs to one read, which uses it from one goroutine.
type monitorTasks struct {
	st                         store.Store
	repositoryName, githubSlug string
	tasks                      []core.Task
}

// assignmentResolveTask loads one poll's repository candidates before any
// matching (req-task-branch-assignment AC-3.4; component-monitor-drift).
func assignmentResolveTask(st store.Store, repositoryName, githubSlug string) func(context.Context) (monitor.TaskResolver, error) {
	return (&monitorTasks{st: st, repositoryName: repositoryName, githubSlug: githubSlug}).load
}

// load reads the tasks and their pull request events, and returns the resolver
// that matches an observed pull request against them.
func (m *monitorTasks) load(ctx context.Context) (monitor.TaskResolver, error) {
	tasks, err := m.st.ListTasksFiltered(ctx, store.TaskFilter{Repositories: []string{m.repositoryName}})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	eventsByID, err := m.st.ListMonitorPullRequestEventsForTasks(ctx, ids)
	if err != nil {
		return nil, err
	}
	m.tasks = tasks
	return func(_ context.Context, headRef string, number int) (string, bool, error) {
		id, ok := monitor.MatchObservedTask(tasks, eventsByID, m.repositoryName, m.githubSlug, headRef, number)
		return id, ok, nil
	}, nil
}

// recordedMerge answers whether Conveyor recorded commitSHA as the merge commit
// of a task that this repository holds as merged. state reads the merge record.
//
// The commits of that merge can hold the merge of another task that landed on
// the merged task's branch, as a member of a crate does. While such a task is
// unfinished its own merge report can be lost, so those commits stay looked up.
func (m *monitorTasks) recordedMerge(state func(context.Context, string, string, time.Time) (monitor.MergeState, string, error)) func(context.Context, string, time.Time) (monitor.RecordedMerge, error) {
	return func(ctx context.Context, commitSHA string, committedAt time.Time) (monitor.RecordedMerge, error) {
		found, taskID, err := state(ctx, m.githubSlug, commitSHA, committedAt)
		if err != nil {
			return monitor.RecordedMerge{}, err
		}
		if found != monitor.MergeRecorded {
			return monitor.RecordedMerge{State: found}, nil
		}
		for _, merged := range m.tasks {
			if merged.ID != taskID || merged.Repo != m.repositoryName || merged.State != core.TaskMerged {
				continue
			}
			record := monitor.RecordedMerge{State: found}
			for _, task := range m.tasks {
				if merged.Branch != "" && task.BaseBranch == merged.Branch && !core.TaskTerminal(task.State) {
					record.LookUpSides = true
				}
			}
			return record, nil
		}
		return monitor.RecordedMerge{}, nil
	}
}
