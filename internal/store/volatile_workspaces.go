package store

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// workspaceRecord is the workspace entity: identity plus its versioned
// policy document, stored as the canonical YAML the API serves.
type workspaceRecord struct {
	core.Workspace
	ConfigYAML string `json:"config_yaml"`
	// ArchivedAt and ArchivedBy are set exactly while Archived is true. They
	// stay out of core.Workspace, whose JSON the workspace routes serve.
	Archived   bool       `json:"archived"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	ArchivedBy string     `json:"archived_by,omitempty"`
}

// ListWorkspaces implements WorkspaceControlStore.
func (m *volatileMemory) ListWorkspaces(context.Context) ([]core.Workspace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]core.Workspace, 0, len(m.workspaces))
	for _, record := range m.workspaces {
		result = append(result, record.Workspace)
	}
	sortWorkspaces(result)
	return result, nil
}

// GetWorkspace implements WorkspaceControlStore.
func (m *volatileMemory) GetWorkspace(_ context.Context, id string) (core.Workspace, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, ok := m.workspaces[id]
	if !ok {
		return core.Workspace{}, fmt.Errorf("%w: workspace %s", ErrNotFound, id)
	}
	return record.Workspace, nil
}

// CreateWorkspace implements WorkspaceControlStore: the record, its repos,
// the creator's operator binding, and the audit event land together.
func (m *volatileMemory) CreateWorkspace(ctx context.Context, id, name string, cfg *config.Config) (core.Workspace, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Workspace{}, err
	}
	_, data, err := StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return core.Workspace{}, err
	}
	m.lock()
	defer m.unlock()
	if _, exists := m.workspaces[id]; exists {
		return core.Workspace{}, ErrWorkspaceConflict
	}
	for _, record := range m.workspaces {
		if strings.EqualFold(strings.Trim(record.Name, " "), strings.Trim(name, " ")) {
			return core.Workspace{}, ErrWorkspaceConflict
		}
	}
	record := workspaceRecord{Workspace: core.Workspace{ID: id, Name: name, ConfigVersion: 1, CreatedAt: time.Now().UTC()}, ConfigYAML: string(data)}
	m.workspaces[id] = record
	m.upsertReposLocked(id, cfg.Repos)
	// The four default sub-forums publish with the workspace under the same
	// mutex (req-forum AC-2.1).
	m.seedForumSubforumsLocked(id, record.CreatedAt)
	if credential, ok := CredentialFromContext(ctx); ok {
		m.memberships[memoryScopedKey{workspace: id, id: credential.OwnerUserID}] = workspaceBinding{Role: core.WorkspaceRoleOperator, CreatedAt: record.CreatedAt}
	}
	m.workspaceEventLocked(ctx, id, core.Event{Kind: "workspace.created", Payload: core.JSONPayload(map[string]any{"id": id, "name": name, "config_version": record.ConfigVersion})})
	m.raiseLocked(changes.Notice{Workspace: id, Kind: changes.Workspace})
	return record.Workspace, nil
}

func (m *volatileMemory) upsertReposLocked(workspaceID string, repos []config.Repo) {
	bases := m.repositories[workspaceID]
	if bases == nil {
		bases = map[string]string{}
		m.repositories[workspaceID] = bases
	}
	for _, repo := range repos {
		bases[repo.Name] = repo.Base
	}
}

// BootstrapConfig implements WorkspaceConfigStore.
func (m *volatileMemory) BootstrapConfig(ctx context.Context, cfg *config.Config) error {
	_, err := m.BootstrapWorkspaceConfig(ctx, cfg)
	return err
}

// BootstrapWorkspaceConfig imports the configured workspace once. Later
// starts canonicalize a legacy stored document and report seeded=false so
// the caller can say the file's workspace sections were ignored.
func (m *volatileMemory) BootstrapWorkspaceConfig(_ context.Context, cfg *config.Config) (bool, error) {
	_, configYAML, err := StampPolicyDocument(config.IssuePublication{}, cfg)
	if err != nil {
		return false, err
	}
	m.lock()
	defer m.unlock()
	if record, exists := m.workspaces[cfg.Workspace]; exists {
		if record.Archived {
			// An archived workspace does not run, so its settings must not
			// stop a start.
			return false, nil
		}
		stored, legacy, parseErr := config.ParseStoredWorkspaceDocument([]byte(record.ConfigYAML), cfg, "stored workspace config")
		if parseErr != nil {
			return false, parseErr
		}
		if legacy {
			canonical, marshalErr := config.MarshalPolicyDocument(stored)
			if marshalErr != nil {
				return false, marshalErr
			}
			// The parser also reports a row that already holds the current
			// text, and a start has nothing to write then.
			if string(canonical) != record.ConfigYAML {
				record.ConfigYAML = string(canonical)
				m.workspaces[cfg.Workspace] = record
			}
		}
		return false, nil
	}
	now := time.Now().UTC()
	emptyRegistry := len(m.workspaces) == 0
	m.workspaces[cfg.Workspace] = workspaceRecord{Workspace: core.Workspace{ID: cfg.Workspace, Name: cfg.Workspace, ConfigVersion: 1, CreatedAt: now}, ConfigYAML: string(configYAML)}
	m.upsertReposLocked(cfg.Workspace, cfg.Repos)
	m.seedForumSubforumsLocked(cfg.Workspace, now)
	// Only the first workspace of an empty registry binds the deployment
	// marker's owner; an established registry binds nobody (DEC-75(4)).
	if owner, active := m.deploymentOwnerLocked(); emptyRegistry && active {
		key := memoryScopedKey{workspace: cfg.Workspace, id: owner}
		if _, bound := m.memberships[key]; !bound {
			m.memberships[key] = workspaceBinding{Role: core.WorkspaceRoleOperator, CreatedAt: now}
		}
	}
	m.raiseLocked(changes.Notice{Workspace: cfg.Workspace, Kind: changes.Workspace})
	return true, nil
}

// WorkspaceConfig implements WorkspaceConfigStore.
func (m *volatileMemory) WorkspaceConfig(ctx context.Context) (config.VersionedDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id := workspaceOrDefault(ctx, "")
	record, ok := m.workspaces[id]
	if !ok {
		return config.VersionedDocument{}, fmt.Errorf("%w: workspace %s", ErrNotFound, id)
	}
	// Legacy harness, setup, and executor keys are dropped before strict
	// decoding (component-runtime; component-persistence).
	document, err := config.DecodeStoredWorkspaceDocument([]byte(record.ConfigYAML))
	if err != nil {
		return config.VersionedDocument{}, fmt.Errorf("decode stored workspace config: %w", err)
	}
	config.StoredRepositoryDefaults(document.Repos)
	if document.Repos == nil {
		document.Repos = []config.Repo{}
	}
	return config.VersionedDocument{Document: document, Version: record.ConfigVersion}, nil
}

// RuntimeConfig composes the stored policy document with the deployment's
// control-plane settings through the shared runtime helper
// (component-runtime; component-persistence). Callers take one value per
// dispatch so a running job never observes a mid-flight policy change.
func (m *volatileMemory) RuntimeConfig(ctx context.Context, deployment *config.Config) (*config.Config, error) {
	if deployment == nil {
		return nil, fmt.Errorf("deployment configuration is required")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	id := workspaceOrDefault(ctx, "")
	record, ok := m.workspaces[id]
	if !ok {
		return nil, fmt.Errorf("%w: workspace %s", ErrNotFound, id)
	}
	base := *deployment
	base.Workspace = id
	return config.ParseRuntimeWorkspaceDocument([]byte(record.ConfigYAML), &base, "stored workspace config")
}

// UpdateWorkspaceConfig implements WorkspaceConfigStore as a compare-and-set
// on the document version.
func (m *volatileMemory) UpdateWorkspaceConfig(ctx context.Context, expectedVersion int64, next *config.Config) (config.UpdateReceipt, error) {
	if _, err := RequireActor(ctx); err != nil {
		return config.UpdateReceipt{}, err
	}
	m.lock()
	defer m.unlock()
	id := workspaceOrDefault(ctx, "")
	record, ok := m.workspaces[id]
	if !ok {
		return config.UpdateReceipt{}, fmt.Errorf("%w: workspace %s", ErrNotFound, id)
	}
	if record.ConfigVersion != expectedVersion {
		return config.UpdateReceipt{}, config.ErrVersionConflict
	}
	var previous config.WorkspaceDocument
	if err := yaml.Unmarshal([]byte(record.ConfigYAML), &previous); err != nil {
		return config.UpdateReceipt{}, fmt.Errorf("decode previous workspace config: %w", err)
	}
	// The turn-on time is stamped from the stored document under the same
	// mutex as the version check (component-persistence; AC-8.3).
	next, data, err := StampPolicyDocument(previous.IssuePublication, next)
	if err != nil {
		return config.UpdateReceipt{}, err
	}
	from := record.ConfigVersion
	record.ConfigYAML, record.ConfigVersion = string(data), record.ConfigVersion+1
	m.workspaces[id] = record
	m.upsertReposLocked(id, next.Repos)
	sections := configDiff(previous, next.PolicyDocument())
	actor := ActorFromContext(ctx)
	event := m.workspaceEventLocked(ctx, id, core.Event{Kind: "config.updated", Payload: core.JSONPayload(map[string]any{
		"from_version": from, "to_version": record.ConfigVersion, "sections": sections,
	})})
	// The next order clock run applies the changed setting
	// (component-persistence, Deadlines; req-bounded-automatic-recovery AC-5.1).
	m.raiseEventDeadlineLocked(id, event)
	// A configuration change, such as enabling the monitor, reaches the timed
	// GitHub fallback (component-persistence, Change notices).
	m.raiseLocked(changes.Notice{Workspace: id, Kind: changes.Workspace})
	return config.UpdateReceipt{
		VersionedDocument: config.VersionedDocument{Document: next.PolicyDocument(), Version: record.ConfigVersion},
		EventID:           event.ID, ActorID: actor.ID, Sections: sections,
	}, nil
}

func configDiff(before, after config.WorkspaceDocument) []string {
	sections := make([]string, 0, 10)
	if before.Workspace != after.Workspace || before.MaxBounces != after.MaxBounces ||
		before.WorkOrderQueueTimeoutText != after.WorkOrderQueueTimeoutText {
		sections = append(sections, "workspace")
	}
	if before.Recovery.AutomaticRecoveries != after.Recovery.AutomaticRecoveries || before.Recovery.WindowText != after.Recovery.WindowText {
		sections = append(sections, "recovery")
	}
	if !reflect.DeepEqual(before.Routing, after.Routing) {
		sections = append(sections, "routing")
	}
	if !reflect.DeepEqual(before.ExecutionSettings, after.ExecutionSettings) {
		sections = append(sections, "execution_settings")
	}
	if !reflect.DeepEqual(before.Repos, after.Repos) {
		sections = append(sections, "repos")
	}
	if !reflect.DeepEqual(before.Monitor, after.Monitor) {
		sections = append(sections, "monitor")
	}
	if before.IssuePublication.Enabled != after.IssuePublication.Enabled || !before.IssuePublication.EnabledAt.Equal(after.IssuePublication.EnabledAt) {
		sections = append(sections, "issue_publication")
	}
	if before.DeleteMergedTaskBranch != after.DeleteMergedTaskBranch {
		sections = append(sections, "delete_merged_task_branch")
	}
	if before.AutoCrateBranch != after.AutoCrateBranch {
		sections = append(sections, "auto_crate_branch")
	}
	if !reflect.DeepEqual(before.Review, after.Review) {
		sections = append(sections, "review")
	}
	if !reflect.DeepEqual(before.Execution, after.Execution) {
		sections = append(sections, "execution")
	}
	if !reflect.DeepEqual(before.RiskPolicy, after.RiskPolicy) {
		sections = append(sections, "risk_policy")
	}
	return sections
}

// ReconcileBlueprintClosures implements BlueprintClosureReconciler: a queued
// parent whose children have all finished is closed.
func (m *volatileMemory) ReconcileBlueprintClosures(ctx context.Context) (int, error) {
	if _, err := RequireActor(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	workspace := workspaceOrDefault(ctx, "")
	var parents []core.Task
	for _, task := range m.tasks {
		if task.Workspace == workspace && task.State == core.TaskQueued {
			parents = append(parents, task)
		}
	}
	sort.Slice(parents, func(i, j int) bool {
		if !parents[i].CreatedAt.Equal(parents[j].CreatedAt) {
			return parents[i].CreatedAt.Before(parents[j].CreatedAt)
		}
		return parents[i].ID < parents[j].ID
	})
	var closed []string
	for _, parent := range parents {
		if m.closeBlueprintParentLocked(ctx, parent.ID) {
			closed = append(closed, parent.ID)
		}
	}
	m.mu.Unlock()
	// Repairs are reported once the lock is released (component-persistence,
	// Drift repair reports).
	for _, id := range closed {
		ReportDriftRepair(ctx, DriftBlueprintParentOpen.For(id))
	}
	return len(closed), nil
}

// Volatile dispatch uses the in-process queue and has no durable jobs to repair.
func (m *volatileMemory) ReconcileQueuedTasks(context.Context) (int, error) { return 0, nil }

// StampPolicyDocument returns a copy of cfg whose issue publication turn-on
// time is stamped from the stored previous value, and that copy's marshaled
// policy document. Every backend's workspace creation, seeding, and update
// writes through it, so a client-sent time is never stored and cfg is never
// mutated (req-delivery-and-forge AC-8.3; component-persistence).
func StampPolicyDocument(previous config.IssuePublication, cfg *config.Config) (*config.Config, []byte, error) {
	stamped := *cfg
	config.StampIssuePublication(previous, &stamped.IssuePublication, time.Now())
	data, err := config.MarshalPolicyDocument(&stamped)
	if err != nil {
		return nil, nil, err
	}
	return &stamped, data, nil
}
