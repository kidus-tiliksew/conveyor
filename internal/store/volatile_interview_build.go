package store

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ InterviewBuildStore = (*volatileMemory)(nil)

// memoryBuildRows writes a Build to a staged copy. live answers the reads of
// what a Build never changes.
type memoryBuildRows struct {
	*memoryDecisionRows
	live    *volatileMemory
	id      string
	receipt *InterviewBuildReceipt
}

// BuildInterview implements InterviewBuildStore. The store mutex holds the whole
// act, and the copy is installed only when every step succeeded.
func (m *volatileMemory) BuildInterview(ctx context.Context, request InterviewBuildRequest) (InterviewBuildResult, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return InterviewBuildResult{}, false, err
	}
	workspace := workspaceOrDefault(ctx, "")
	if err := PrepareInterviewBuild(ctx, workspace, request); err != nil {
		return InterviewBuildResult{}, false, err
	}
	var result InterviewBuildResult
	var replayed bool
	// A running merge relies on the present modes, so a Build waits for it as a
	// mode change does.
	err := m.WithTaskSideEffectLock(ctx, DecisionPolicyLockKey, func(ctx context.Context) error {
		m.lock()
		defer m.unlock()
		staged, stagedCtx := m.stageInterviewBuildLocked(ctx)
		rows := &memoryBuildRows{memoryDecisionRows: staged.decisionRowsLocked(stagedCtx), live: m, id: request.InterviewID}
		var err error
		if result, replayed, err = BuildInterview(stagedCtx, rows, request); err != nil || replayed {
			return err
		}
		m.publishInterviewBuildLocked(ctx, staged)
		if m.interviewBuilds == nil {
			m.interviewBuilds = map[memoryScopedKey]InterviewBuildReceipt{}
		}
		m.interviewBuilds[rows.key()] = *rows.receipt
		return nil
	})
	if err != nil {
		return InterviewBuildResult{}, false, err
	}
	return result, replayed, nil
}

// GetInterviewBuild implements InterviewBuildStore.
func (m *volatileMemory) GetInterviewBuild(ctx context.Context, interviewID string) (InterviewBuildResult, error) {
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return InterviewBuildResult{}, ErrWorkspaceRequired
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	receipt, ok := m.interviewBuilds[memoryScopedKey{workspace: workspace, id: interviewID}]
	if !ok {
		return InterviewBuildResult{}, fmt.Errorf("%w: build of interview %s", ErrNotFound, interviewID)
	}
	return cloneInterviewBuildResult(receipt.Result)
}

// cloneInterviewBuildResult keeps a caller's change out of the stored receipt.
func cloneInterviewBuildResult(result InterviewBuildResult) (InterviewBuildResult, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return InterviewBuildResult{}, err
	}
	var copied InterviewBuildResult
	return copied, json.Unmarshal(raw, &copied)
}

// stageInterviewBuildLocked copies every collection that a Build writes.
func (m *memory) stageInterviewBuildLocked(ctx context.Context) (*memory, context.Context) {
	staged, stagedCtx := m.stagePlanActLocked(ctx)
	staged.requirements, staged.requirementVersions = maps.Clone(m.requirements), cloneStartOverSlices(m.requirementVersions)
	staged.decisions, staged.decisionModes = maps.Clone(m.decisions), maps.Clone(m.decisionModes)
	staged.decisionConfirmations, staged.decisionSupersessionSweeps = maps.Clone(m.decisionConfirmations), maps.Clone(m.decisionSupersessionSweeps)
	// A Build reads these and writes none of them.
	staged.systemDesignVersions, staged.monitorDrift = m.systemDesignVersions, m.monitorDrift
	return staged, stagedCtx
}

func (m *memory) publishInterviewBuildLocked(ctx context.Context, staged *memory) {
	m.requirements, m.requirementVersions = staged.requirements, staged.requirementVersions
	m.decisions, m.decisionModes = staged.decisions, staged.decisionModes
	m.decisionConfirmations, m.decisionSupersessionSweeps = staged.decisionConfirmations, staged.decisionSupersessionSweeps
	m.crates, m.dependencies = staged.crates, staged.dependencies
	m.publishPlanActLocked(ctx, staged)
}

func (r *memoryBuildRows) key() memoryScopedKey {
	return memoryScopedKey{workspace: r.workspace, id: r.id}
}

func (r *memoryBuildRows) Interview() (core.Interview, error) {
	row, ok := r.live.interviews[r.key()]
	if !ok {
		return core.Interview{}, InterviewNotFound(r.id)
	}
	return row.interview()
}

func (r *memoryBuildRows) Receipt() (*InterviewBuildReceipt, error) {
	receipt, ok := r.live.interviewBuilds[r.key()]
	if !ok {
		return nil, nil
	}
	var err error
	receipt.Result, err = cloneInterviewBuildResult(receipt.Result)
	return &receipt, err
}

func (r *memoryBuildRows) Role(userID string) (core.WorkspaceRole, error) {
	binding, ok := r.live.memberships[memoryScopedKey{workspace: r.workspace, id: userID}]
	if !ok || !r.live.userActive(userID) || r.live.archivedLocked(r.workspace) {
		return "", nil
	}
	return binding.Role, nil
}

func (r *memoryBuildRows) Authority() (int64, core.DecisionMode, error) {
	record, ok := r.live.workspaces[r.workspace]
	if !ok {
		return 0, "", fmt.Errorf("%w: workspace %s", ErrNotFound, r.workspace)
	}
	return record.ConfigVersion, r.m.storedDecisionModeLocked(r.workspace, DecisionModeWorkspace, r.workspace), nil
}

func (r *memoryBuildRows) CreateRequirement(requirement core.Requirement, first core.RequirementVersion) (core.RequirementVersion, error) {
	_, version, err := r.m.CreateRequirement(r.ctx, requirement, first)
	return version, err
}

func (r *memoryBuildRows) ConfirmRequirement(id string, version int) error {
	_, _, err := r.m.ConfirmRequirementVersion(r.ctx, id, version, 0)
	return err
}

func (r *memoryBuildRows) CreateCrate(input CrateInput) (Crate, error) {
	return r.m.CreateCrate(r.ctx, input)
}

func (r *memoryBuildRows) SetMode(target DecisionModeTarget, mode core.DecisionMode) error {
	return r.m.writeDecisionModeLocked(r.ctx, r.workspace, target, mode)
}

func (r *memoryBuildRows) CreateTask(ctx context.Context, task core.Task, attached TaskContextInput) error {
	return r.m.CreateTaskWithDependenciesAndContext(ctx, task, nil, attached)
}

func (r *memoryBuildRows) SaveReceipt(receipt InterviewBuildReceipt) error {
	var err error
	receipt.Result, err = cloneInterviewBuildResult(receipt.Result)
	r.receipt = &receipt
	return err
}
