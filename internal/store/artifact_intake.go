package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type ArtifactUpload struct {
	Name        string
	ContentType string
	Content     []byte
}

// PrepareIntakeArtifacts validates every attachment before any task write
// (component-artifacts; req-intake-and-triage REQ-1).
func PrepareIntakeArtifacts(t core.Task, uploads []ArtifactUpload) ([]core.Artifact, error) {
	result := make([]core.Artifact, len(uploads))
	for i, u := range uploads {
		media, err := core.ValidateArtifactMedia(u.ContentType, u.Content)
		if err != nil {
			return nil, fmt.Errorf("attachment %q: %w", u.Name, err)
		}
		result[i] = core.Artifact{Workspace: t.Workspace, TaskID: t.ID, Name: u.Name, ContentType: media, Role: core.ArtifactRoleTaskContext, CreatedAt: t.CreatedAt}
	}
	return result, nil
}

func IntakeFinalizedEvent(t core.Task) core.Event {
	return core.Event{TaskID: t.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskClaiming, "to": core.TaskQueued, "command": core.TaskIntakeFinalize})}
}
func IntakeArtifactEvent(t core.Task, a core.Artifact) core.Event {
	return core.Event{TaskID: t.ID, Kind: "artifact.attached", Payload: core.JSONPayload(map[string]any{"artifact_id": a.ID, "content_type": a.ContentType, "name": a.Name})}
}

// stageTaskCreationLocked copies every collection that creating a task can
// change, so a failed creation leaves the store as it was. The caller holds
// the store mutex and installs a successful copy with
// publishTaskCreationLocked.
func (m *memory) stageTaskCreationLocked() *memory {
	staged := &memory{tasks: maps.Clone(m.tasks), crates: maps.Clone(m.crates), dependencies: maps.Clone(m.dependencies), events: cloneStartOverSlices(m.events), lineage: m.lineage.clone(), artifacts: maps.Clone(m.artifacts), requirements: m.requirements, systemDesigns: m.systemDesigns, planningSessions: m.planningSessions, repositoryInstalls: cloneStartOverSlices(m.repositoryInstalls), specs: cloneStartOverSlices(m.specs), interventions: cloneStartOverSlices(m.interventions), nextEventID: m.nextEventID, nextReviewID: m.nextReviewID,
		// An intake plan filed for approval creates its risk order in the
		// same act (req-risk-based-review AC-4.7).
		jobs: cloneStartOverSlices(m.jobs), workOrders: maps.Clone(m.workOrders), riskOrders: maps.Clone(m.riskOrders), riskRatings: m.riskRatings, taskActivity: maps.Clone(m.taskActivity),
		// Saved versions change with the events an act records. The act reads
		// decisions and design text to save cited decisions and writes neither.
		staleContext: m.staleContext.clone(), decisions: m.decisions, systemDesignVersions: m.systemDesignVersions}
	stageNotices(staged)
	for k, a := range staged.artifacts {
		a.links = slices.Clone(a.links)
		staged.artifacts[k] = a
	}
	return staged
}

// publishTaskCreationLocked installs a staged creation and then publishes its
// notices. The caller holds the store mutex.
func (m *memory) publishTaskCreationLocked(staged *memory) {
	m.tasks, m.crates, m.dependencies, m.events, m.lineage, m.artifacts, m.repositoryInstalls, m.nextEventID = staged.tasks, staged.crates, staged.dependencies, staged.events, staged.lineage, staged.artifacts, staged.repositoryInstalls, staged.nextEventID
	m.specs, m.interventions, m.nextReviewID = staged.specs, staged.interventions, staged.nextReviewID
	m.jobs, m.workOrders, m.riskOrders, m.taskActivity = staged.jobs, staged.workOrders, staged.riskOrders, staged.taskActivity
	m.staleContext = staged.staleContext
	m.publishStaged(staged)
}

func (m *memory) CreateTaskWithAttachments(ctx context.Context, t core.Task, ids []string, attached TaskContextInput, uploads []ArtifactUpload) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if t.Workspace != workspaceOrDefault(ctx, t.Workspace) {
		return fmt.Errorf("task workspace mismatch")
	}
	artifacts, err := PrepareIntakeArtifacts(t, uploads)
	if err != nil {
		return err
	}
	if _, err = core.TransitionTask(core.TaskClaiming, core.TaskIntakeFinalize); err != nil {
		return err
	}
	if strings.ContainsRune(ActorFromContext(ctx).ID, 0) {
		return fmt.Errorf("audit actor contains NUL")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	staged := m.stageTaskCreationLocked()
	t.State = core.TaskClaiming
	t.GateKind = ""
	if err = staged.createTaskWithContextLocked(ctx, t, ids, attached, nil); err != nil {
		return err
	}
	for i, a := range artifacts {
		stored, err := staged.createArtifactLocked(ctx, a, uploads[i].Content)
		if err != nil {
			return err
		}
		staged.appendEventLocked(ctx, IntakeArtifactEvent(t, stored))
	}
	t = staged.tasks[t.ID]
	t.State = core.TaskQueued
	t.GateKind = core.GateKindFor(core.TaskQueued, core.TaskIntakeFinalize)
	staged.tasks[t.ID] = t
	staged.appendEventLocked(ctx, IntakeFinalizedEvent(t))
	m.publishTaskCreationLocked(staged)
	return nil
}
