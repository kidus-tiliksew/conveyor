package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ InterviewStore = (*volatileMemory)(nil)

// memoryInterview keeps the state in its stored form, as the durable backends
// do, so no caller shares a list or a pointer with the store.
type memoryInterview struct {
	summary core.InterviewSummary
	stored  []byte
}

func (row memoryInterview) interview() (core.Interview, error) {
	interview := core.Interview{ID: row.summary.ID, WorkspaceID: row.summary.WorkspaceID, Revision: row.summary.Revision, CreatedAt: row.summary.CreatedAt, UpdatedAt: row.summary.UpdatedAt}
	if err := interview.DecodeStoredInterview(row.stored); err != nil {
		return core.Interview{}, err
	}
	return interview, nil
}

// CreateInterview implements InterviewStore.
func (m *volatileMemory) CreateInterview(ctx context.Context, state core.InterviewState) (core.Interview, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Interview{}, err
	}
	write, err := PrepareInterviewWrite(ctx, workspaceOrDefault(ctx, ""), state)
	if err != nil {
		return core.Interview{}, err
	}
	interview, err := write.NewInterview()
	if err != nil {
		return core.Interview{}, err
	}
	m.lock()
	defer m.unlock()
	if _, ok := m.workspaces[write.Workspace]; !ok {
		return core.Interview{}, fmt.Errorf("%w: workspace %s", ErrNotFound, write.Workspace)
	}
	if m.interviews == nil {
		m.interviews = map[memoryScopedKey]memoryInterview{}
	}
	m.interviews[memoryScopedKey{workspace: write.Workspace, id: interview.ID}] = memoryInterview{interview.Summary(), write.Stored}
	m.appendEventLocked(ctx, InterviewEvent(InterviewCreatedEvent, interview))
	return interview, nil
}

// ListInterviews implements InterviewStore.
func (m *volatileMemory) ListInterviews(ctx context.Context, query InterviewListQuery) (InterviewPage, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return InterviewPage{}, ErrWorkspaceRequired
	}
	query = query.Normalized()
	m.mu.RLock()
	defer m.mu.RUnlock()
	items := []core.InterviewSummary{}
	for key, row := range m.interviews {
		if key.workspace == workspace {
			items = append(items, row.summary)
		}
	}
	slices.SortFunc(items, func(a, b core.InterviewSummary) int {
		return cmp.Or(b.UpdatedAt.Compare(a.UpdatedAt), strings.Compare(a.ID, b.ID))
	})
	start := min(query.Offset, len(items))
	return InterviewPage{Items: slices.Clone(items[start:min(start+query.Limit, len(items))]), Total: len(items)}, nil
}

// GetInterview implements InterviewStore.
func (m *volatileMemory) GetInterview(ctx context.Context, id string) (core.Interview, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return core.Interview{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	row, ok := m.interviews[memoryScopedKey{workspace: workspace, id: id}]
	if !ok {
		return core.Interview{}, InterviewNotFound(id)
	}
	return row.interview()
}

// SaveInterview implements InterviewStore. The store mutex holds the revision
// check, the state and its event together.
func (m *volatileMemory) SaveInterview(ctx context.Context, id string, expectedRevision int64, state core.InterviewState) (core.Interview, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Interview{}, err
	}
	write, err := PrepareInterviewWrite(ctx, workspaceOrDefault(ctx, ""), state)
	if err != nil {
		return core.Interview{}, err
	}
	m.lock()
	defer m.unlock()
	key := memoryScopedKey{workspace: write.Workspace, id: id}
	row, ok := m.interviews[key]
	if !ok {
		return core.Interview{}, InterviewNotFound(id)
	}
	_, built := m.interviewBuilds[key]
	interview, err := write.Replace(id, row.stored, row.summary.Revision, expectedRevision, built, row.summary.CreatedAt)
	if err != nil {
		return core.Interview{}, err
	}
	m.interviews[key] = memoryInterview{interview.Summary(), write.Stored}
	m.appendEventLocked(ctx, InterviewEvent(InterviewSavedEvent, interview))
	return interview, nil
}
