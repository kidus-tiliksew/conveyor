package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// TaskFilter is the one predicate set the Tasks list and the Board both send
// to the server (AC-2.4). It is shared rather than duplicated so the two
// surfaces cannot drift into filtering differently, and every member is
// evaluated by the store in its own query language — never by narrowing a
// fully-loaded workspace in Go (AC-2.3).
//
// UpdatedFrom/UpdatedTo bound the task's last activity: the time of its
// newest event by (at, id), or its creation instant until one arrives. That is
// the LastEventAt activity markers report and the value both surfaces label
// "Updated" (component-persistence). The range is half-open: UpdatedFrom is
// inclusive, UpdatedTo exclusive.
//
// CreatedFrom/CreatedTo bound the task's persisted creation instant. Later
// events never change whether a task matches. They remain a separate,
// compatible predicate rather than an alias for the Updated bounds; when both
// families are set a task must satisfy both. The range is half-open:
// CreatedFrom is inclusive, CreatedTo exclusive.
//
// ServesRequirementIDs and GoverningDesignIDs name documents the task carries
// as attached context. Both fold the same append-only attachment stream the
// read model folds (see ActiveTaskContextReferences), so a detached document
// stops matching exactly when the row stops showing it.
//
// Every list member is a disjunction — a task matches when it satisfies any of
// the listed states, repositories, requirements, or designs — while distinct
// members still intersect. An empty list leaves that member inactive.
type TaskFilter struct {
	States []core.TaskState
	// PlanStates selects tasks holding any listed plan state. It orders
	// nothing (component-http-api invariant 20; DEC-125(5)).
	PlanStates   []core.PlanState
	Repositories []string
	// Assignee is one single-valued selector. Empty leaves the member inactive,
	// "unassigned" selects tasks without an assignee, and every other value is
	// matched as an exact user ID. An unknown ID therefore matches no tasks.
	Assignee string
	// Query narrows on the row's own identifying text — title, ID, source, and
	// assigned branch — case-insensitively.
	Query                string
	UpdatedFrom          time.Time
	UpdatedTo            time.Time
	CreatedFrom          time.Time
	CreatedTo            time.Time
	ServesRequirementIDs []string
	GoverningDesignIDs   []string
	// Crate selects the members of one crate by exact crate ID. Empty leaves
	// the member inactive, and an unknown ID matches no tasks. It orders
	// nothing and no delivery read sets it (component-crates invariant 1;
	// component-http-api).
	Crate string
	// NoCrate selects tasks that belong to no crate. It cannot be combined
	// with Crate (req-crates AC-9.1; component-crates invariant 42).
	NoCrate bool
	// Open is a store-side member no route parses: it selects tasks in a state
	// other than merged and closed that no other task names as its parent, the
	// inbox's candidate set (component-http-api; feature-operator-next-action
	// NA-5). It intersects with every other member, States included.
	Open bool
	// ExcludeBlueprintAnchors is a store-side member no route parses: it
	// leaves out every task that another task names as its parent, the
	// core.BlueprintAnchor predicate, inside the read itself, so a page, its
	// offset, and its total count only the rows the Board shows
	// (component-web-task-surfaces invariant 15; req-operator-next-action
	// AC-6.12). The Board's activity read sets it; GET /v1/reviews does not.
	ExcludeBlueprintAnchors bool
	// Stale selects open tasks whose saved document or decision versions no
	// longer match the committed authority and that had no implementation,
	// verification, or review claim. It applies before paging and totals. An
	// unset member is left out of the encoded filter, so a cache scope that
	// encodes a filter stays the same as before the member existed.
	Stale bool `json:",omitempty"`
}

// Active reports whether any predicate would narrow the workspace. Callers that
// have a cheaper unfiltered read path use it to keep that path byte-identical.
func (f TaskFilter) Active() bool {
	return len(f.States) > 0 || len(f.PlanStates) > 0 || len(f.Repositories) > 0 || f.Assignee != "" || f.Query != "" || !f.UpdatedFrom.IsZero() ||
		!f.UpdatedTo.IsZero() || !f.CreatedFrom.IsZero() || !f.CreatedTo.IsZero() || len(f.ServesRequirementIDs) > 0 ||
		len(f.GoverningDesignIDs) > 0 || f.Open || f.ExcludeBlueprintAnchors || f.Crate != "" || f.NoCrate || f.Stale
}

// Validate rejects a range no task can satisfy, so an inverted range fails at
// the edge instead of silently rendering an empty workspace. It also refuses
// NoCrate together with Crate (req-crates AC-9.1; component-crates
// invariant 42).
func (f TaskFilter) Validate() error {
	if !f.UpdatedFrom.IsZero() && !f.UpdatedTo.IsZero() && !f.UpdatedFrom.Before(f.UpdatedTo) {
		return fmt.Errorf("task operations updated_from must precede updated_to")
	}
	if !f.CreatedFrom.IsZero() && !f.CreatedTo.IsZero() && !f.CreatedFrom.Before(f.CreatedTo) {
		return fmt.Errorf("task operations created_from must precede created_to")
	}
	if f.NoCrate && f.Crate != "" {
		return ErrNoCrateWithCrate
	}
	return nil
}

// ErrNoCrateWithCrate is the TaskFilter.Validate refusal when NoCrate is true
// and Crate is set (req-crates AC-9.1; component-crates invariant 42).
var ErrNoCrateWithCrate = errors.New("no_crate cannot be combined with crate")

// TaskOperationsQuery is the bounded input for the daily Tasks projection.
// A zero Limit preserves the historical unpaginated array response; callers
// that opt into pagination use a positive Limit and receive Total alongside
// the selected page. IncludePlanText is the explicit opt-in for the latest
// plans' text: the projection renders plan status from version and approval
// alone, so a page states metadata and transfers no plan text unless asked
// (component-persistence, Metrics and database read accounting).
type TaskOperationsQuery struct {
	TaskFilter
	Limit           int
	Offset          int
	IncludePlanText bool
}

// CallerAttentionQuery is the bounded input for the personal attention read.
// UserID is derived from the authenticated credential at the HTTP boundary;
// clients never select another member's subject.
type CallerAttentionQuery struct {
	UserID string
	Limit  int
	Offset int
}

func (q CallerAttentionQuery) Validate() error {
	if strings.TrimSpace(q.UserID) == "" {
		return fmt.Errorf("caller attention user id is required")
	}
	if q.Limit <= 0 {
		return fmt.Errorf("caller attention limit must be positive")
	}
	return (TaskOperationsQuery{Limit: q.Limit, Offset: q.Offset}).Validate()
}

// MaxTaskOperationsLimit bounds a single page, and MaxTaskOperationsOffset is
// the largest offset the projection can represent: the Postgres page query
// binds LIMIT/OFFSET as int32, so a larger offset silently wraps — to a
// negative bound Postgres rejects, or worse to a small positive one that pages
// from an unrelated position — where the memory store returns an empty page.
// Both stores reject the out-of-range query instead, so pagination stays
// equivalent across them.
const (
	MaxTaskOperationsLimit  = 200
	MaxTaskOperationsOffset = math.MaxInt32
)

// Validate rejects pagination that the stores cannot represent identically. It
// runs at the HTTP edge and again inside each store, so no caller can reach a
// backend with an unrepresentable bound.
func (q TaskOperationsQuery) Validate() error {
	switch {
	case q.Limit < 0 || q.Limit > MaxTaskOperationsLimit:
		return fmt.Errorf("task operations limit must be between 1 and %d", MaxTaskOperationsLimit)
	case q.Offset < 0 || q.Offset > MaxTaskOperationsOffset:
		return fmt.Errorf("task operations offset must be between 0 and %d", MaxTaskOperationsOffset)
	}
	return q.TaskFilter.Validate()
}

// TaskOperationsPage batches the task rows with only the event and plan data
// consumed by the Tasks HTTP projection. It deliberately does not carry full
// task histories.
type TaskOperationsPage struct {
	Tasks  []core.Task
	Events map[string][]core.Event
	Plans  map[string]core.SpecVersion
	Total  int
}

// TaskPage is the bounded task-only projection used by activity. It omits the
// context events and latest plans that the richer Tasks surface consumes.
type TaskPage struct {
	Tasks []core.Task
	Total int
}

// RecoveryRefreeze carries the recovered order's execution timeout from the
// task's frozen per-stage timeout. Recovery never rewrites frozen policy
// (req-task-lifecycle-and-queue AC-5.1, AC-5.2; DEC-47).
type RecoveryRefreeze struct {
	ExecutionTimeoutText string
}

type DependencyBlockers struct {
	BlockingTaskIDs      []string
	UnsatisfiableTaskIDs []string
}

type DependencyRemovalRequest struct {
	TaskID          string `json:"task_id"`
	DependsOnTaskID string `json:"depends_on_task_id"`
	Reason          string `json:"reason"`
	RequestID       string `json:"request_id"`
}

type DependencyAdditionRequest struct {
	TaskID          string `json:"task_id"`
	DependsOnTaskID string `json:"depends_on_task_id"`
	Reason          string `json:"reason"`
	RequestID       string `json:"request_id"`
}

type DependencyAdditionResult struct {
	Task      core.Task `json:"task"`
	RequestID string    `json:"request_id"`
	Added     bool      `json:"added"`
}

type DependencyRemovalResult struct {
	Task      core.Task `json:"task"`
	RequestID string    `json:"request_id"`
	Removed   bool      `json:"removed"`
}

// StalledState is derived presentation data for operator-actionable work that
// cannot make forward progress on its own.
type StalledState struct {
	Needed            bool           `json:"needed"`
	Reason            string         `json:"reason"`
	WorkOrder         core.WorkOrder `json:"work_order"`
	LastFailure       string         `json:"last_failure,omitempty"`
	BlockingTaskIDs   []string       `json:"blocking_task_ids,omitempty"`
	UnsatisfiableEdge bool           `json:"unsatisfiable_edge,omitempty"`
}

func StalledTask(orders []core.WorkOrder) *StalledState {
	for i := len(orders) - 1; i >= 0; i-- {
		// Waiting unclaimed is never a stall: a stored stale order reads as the
		// queued order the clock returns (req-task-lifecycle-and-queue AC-9.4,
		// AC-9.5).
		order := core.NormalizeLegacyStaleWorkOrder(orders[i], time.Now().UTC())
		switch order.State {
		case core.WorkOrderQueued, core.WorkOrderTimedOut:
		default:
			continue
		}
		reason := ""
		switch {
		case len(order.UnsatisfiableTaskIDs) > 0:
			reason = "dependency reached a terminal state without merging"
		case order.RetrySuppressed:
			reason = "automatic retry is suppressed"
		case order.AutomaticRetryCount >= 2 && strings.TrimSpace(order.LastFailureMessage) != "":
			reason = "dispatch is failing repeatedly"
		}
		if reason != "" {
			failure := strings.TrimSpace(order.LastFailureMessage)
			if failure == "" {
				failure = strings.TrimSpace(order.LastFailureDetail)
			}
			return &StalledState{
				Needed: true, Reason: reason, WorkOrder: order, LastFailure: failure,
				BlockingTaskIDs:   append([]string(nil), order.UnsatisfiableTaskIDs...),
				UnsatisfiableEdge: len(order.UnsatisfiableTaskIDs) > 0,
			}
		}
	}
	return nil
}

type memoryDependencyRemoval struct {
	Request DependencyRemovalRequest
	Actor   Actor
}

type memoryDependencyAddition struct {
	Request DependencyAdditionRequest
	Actor   Actor
	Added   bool
}

func (m *memory) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, false, err
	}
	return m.materializeApprovedSpecVersionAtGate(ctx, taskID, version, TaskTitleSecrets{})
}

func (m *volatileMemory) MaterializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int) ([]core.Task, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, false, err
	}
	return m.memory.materializeApprovedSpecVersionAtGate(ctx, taskID, version, ReadTaskTitleSecrets(ctx, m))
}

func (m *memory) materializeApprovedSpecVersionAtGate(ctx context.Context, taskID string, version int, secrets TaskTitleSecrets) ([]core.Task, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	parent, ok := m.tasks[taskID]
	if !ok {
		return nil, false, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	versions := m.specs[taskID]
	if parent.State != core.TaskAwaiting || parent.GateKind != core.GateKindPlanApproval ||
		len(versions) == 0 || versions[len(versions)-1].Version != version ||
		!versions[len(versions)-1].Approved {
		return nil, false, nil
	}
	children, _, err := m.approveSpecVersionAndMaterializeLocked(ctx, taskID, version, secrets)
	if err != nil {
		return nil, false, err
	}
	return children, true, nil
}

func (m *memory) ApproveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int) ([]core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	return m.approveSpecVersionAndMaterialize(ctx, taskID, version, TaskTitleSecrets{})
}

// ApproveSpecVersionAndMaterialize reads the stored secrets before the store
// lock, as applyVerification does.
func (m *volatileMemory) ApproveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int) ([]core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	return m.memory.approveSpecVersionAndMaterialize(ctx, taskID, version, ReadTaskTitleSecrets(ctx, m))
}

func (m *memory) approveSpecVersionAndMaterialize(ctx context.Context, taskID string, version int, secrets TaskTitleSecrets) ([]core.Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	children, _, err := m.approveSpecVersionAndMaterializeLocked(ctx, taskID, version, secrets)
	return children, err
}

// NewTaskBaseBranch is the base branch of a new task whose source states base.
// A source written by an earlier release can hold an empty one, and a task
// without a base branch can be neither checked out nor submitted. A stated base
// stays as it is.
func NewTaskBaseBranch(base string) string {
	if strings.TrimSpace(base) == "" {
		return "main"
	}
	return base
}

// approveSpecVersionAndMaterializeLocked approves a materializing version
// under m.mu. It returns every child of the decomposition and, in the same
// order, the IDs of those this call created.
func (m *memory) approveSpecVersionAndMaterializeLocked(ctx context.Context, taskID string, version int, secrets TaskTitleSecrets) ([]core.Task, []string, error) {
	versions := m.specs[taskID]
	if len(versions) == 0 || versions[len(versions)-1].Version != version {
		return nil, nil, fmt.Errorf("spec version %d for task %s not found or superseded", version, taskID)
	}
	parent, ok := m.tasks[taskID]
	if !ok {
		return nil, nil, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	// A legacy materializing approval waits for the version's open risk
	// order under enforce, as an ordinary approval does
	// (req-risk-based-review AC-4.8).
	if err := m.planApprovalRiskRefusalLocked(ctx, taskID, version); err != nil {
		return nil, nil, err
	}
	var decomposition []core.BlueprintDecompositionItem
	if len(versions[len(versions)-1].Decomposition) > 0 {
		if err := json.Unmarshal(versions[len(versions)-1].Decomposition, &decomposition); err != nil {
			return nil, nil, fmt.Errorf("decode blueprint decomposition: %w", err)
		}
	}
	wasApproved := versions[len(versions)-1].Approved
	if len(decomposition) == 0 {
		if !wasApproved {
			versions[len(versions)-1].Approved = true
			versions[len(versions)-1].ApprovedAt = time.Now().UTC()
			m.specs[taskID] = versions
			m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})})
		}
		return nil, nil, nil
	}
	if err := core.ValidateBlueprintDecomposition(decomposition); err != nil {
		return nil, nil, err
	}
	baseBranches := make(map[string]string, len(decomposition))
	for _, item := range decomposition {
		repo := strings.TrimSpace(item.Repo)
		baseBranch, exists := m.repositories[parent.Workspace][repo]
		if !exists {
			return nil, nil, fmt.Errorf("blueprint %s repository %q is not configured in workspace %s", item.ID, item.Repo, parent.Workspace)
		}
		baseBranches[item.ID] = NewTaskBaseBranch(baseBranch)
	}
	createdAt := time.Now().UTC()
	childrenBySub := map[string]core.Task{}
	for _, existing := range m.tasks {
		if existing.ParentTaskID != taskID || existing.OriginSubID == "" {
			continue
		}
		current, exists := childrenBySub[existing.OriginSubID]
		if !exists || blueprintChildPrecedes(existing, current) {
			childrenBySub[existing.OriginSubID] = existing
		}
	}
	// The refusal precedes every write, so a failed secret read leaves the
	// version unapproved and creates no child (req-security-boundaries REQ-3).
	var titleRedactor *redact.Redactor
	if slices.ContainsFunc(decomposition, func(item core.BlueprintDecompositionItem) bool {
		_, exists := childrenBySub[item.ID]
		return !exists
	}) {
		var err error
		if titleRedactor, err = secrets.Redactor(); err != nil {
			return nil, nil, err
		}
	}
	createdSubs := make(map[string]struct{}, len(decomposition))
	for _, item := range decomposition {
		if _, exists := childrenBySub[item.ID]; exists {
			continue
		}
		id := core.NewTaskID()
		for {
			if _, exists := m.tasks[id]; !exists {
				break
			}
			id = core.NewTaskID()
		}
		title, titleStats := BlueprintChildTitle(titleRedactor, item.Summary)
		child := core.Task{
			ID: id, Workspace: parent.Workspace,
			Source: fmt.Sprintf("blueprint:%s@v%d#%s", parent.ID, version, item.ID),
			Title:  title,
			Body:   fmt.Sprintf("%s\n\nDefined by blueprint task %s, spec version %d (%s).", strings.TrimSpace(item.Summary), parent.ID, version, item.ID),
			Class:  parent.Class, Level: parent.Level,
			SpecApproval: parent.SpecApproval, PlanState: parent.PlanState, MergeApproval: parent.MergeApproval,
			PolicyVersion: parent.PolicyVersion,
			SetupContract: parent.SetupContract, Repo: strings.TrimSpace(item.Repo),
			BaseBranch: baseBranches[item.ID], Branch: gitx.BranchName(id),
			State: core.TaskQueued, NextStage: core.StageImplement,
			ParentTaskID: parent.ID, OriginSpecVersion: version, OriginSubID: item.ID,
			CreatedAt: createdAt,
		}
		// A materialized legacy child copies its parent's plan state
		// (component-task-lifecycle invariant 50).
		if err := PrepareTaskPlanState(&child); err != nil {
			return nil, nil, err
		}
		m.tasks[id] = child
		childrenBySub[item.ID] = child
		createdSubs[item.ID] = struct{}{}
		m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "task.created", Payload: TaskCreatedPayload(WithTaskTitleRedactions(ctx, titleStats), child), At: createdAt})
		m.appendEventLocked(ctx, IntakePlanStateEvent(child))
	}
	for _, item := range decomposition {
		if _, created := createdSubs[item.ID]; !created {
			continue
		}
		child := childrenBySub[item.ID]
		if m.dependencies[child.ID] == nil {
			m.dependencies[child.ID] = map[string]struct{}{}
		}
		for _, dependency := range item.DependsOn {
			dependencyID := childrenBySub[dependency].ID
			m.dependencies[child.ID][dependencyID] = struct{}{}
			m.appendEventLocked(ctx, core.Event{TaskID: child.ID, Kind: "task.dependency_added", At: createdAt,
				Payload: core.JSONPayload(map[string]string{"task_id": child.ID, "depends_on_task_id": dependencyID})})
		}
	}
	if !wasApproved {
		versions[len(versions)-1].Approved = true
		versions[len(versions)-1].ApprovedAt = createdAt
		m.specs[taskID] = versions
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})})
	}
	if len(createdSubs) > 0 {
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: "blueprint.materialized", Payload: core.JSONPayload(map[string]any{
			"version": version, "children_created": len(createdSubs), "children_total": len(decomposition),
		})})
	}
	result := make([]core.Task, 0, len(childrenBySub))
	var created []string
	for _, item := range decomposition {
		child := childrenBySub[item.ID]
		result = append(result, m.hydrateTaskLocked(child))
		if _, isNew := createdSubs[item.ID]; isNew {
			created = append(created, child.ID)
		}
	}
	return result, created, nil
}

func blueprintChildPrecedes(candidate, current core.Task) bool {
	if candidate.OriginSpecVersion != current.OriginSpecVersion {
		return candidate.OriginSpecVersion < current.OriginSpecVersion
	}
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.Before(current.CreatedAt)
	}
	return candidate.ID < current.ID
}

func (m *memory) ListBlockingTaskIDs(_ context.Context, taskID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.tasks[taskID]; !ok {
		return nil, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	var result []string
	for dependencyID := range m.dependencies[taskID] {
		if dependency, ok := m.tasks[dependencyID]; ok && dependency.State != core.TaskMerged {
			result = append(result, dependencyID)
		}
	}
	sort.Strings(result)
	return result, nil
}

func (m *memory) ValidateTaskDependencies(ctx context.Context, dependencyIDs []string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	seen := map[string]bool{}
	for _, dependencyID := range dependencyIDs {
		dependencyID = strings.TrimSpace(dependencyID)
		if dependencyID == "" || seen[dependencyID] {
			return Refusef("depends_on contains an empty or duplicate task id")
		}
		seen[dependencyID] = true
		dependency, ok := m.tasks[dependencyID]
		if !ok {
			return Refusef("dependency task %s not found", dependencyID)
		}
		if workspace != "" && dependency.Workspace != workspace {
			return Refusef("dependency task %s belongs to another workspace", dependencyID)
		}
		if core.TaskTerminal(dependency.State) {
			return Refusef("dependency task %s is not open", dependencyID)
		}
	}
	return nil
}

func (m *memory) ListDependentTaskIDs(_ context.Context, taskID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var result []string
	for dependentID, dependencies := range m.dependencies {
		if _, ok := dependencies[taskID]; ok {
			result = append(result, dependentID)
		}
	}
	sort.Strings(result)
	return result, nil
}

func (m *memory) ListDependencyBlockers(ctx context.Context, taskIDs []string) (map[string]DependencyBlockers, error) {
	if len(taskIDs) == 0 {
		return map[string]DependencyBlockers{}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, _ := WorkspaceFromContext(ctx)
	requested := make(map[string]struct{}, len(taskIDs))
	for _, taskID := range taskIDs {
		requested[taskID] = struct{}{}
	}
	result := map[string]DependencyBlockers{}
	for dependentID, dependencies := range m.dependencies {
		if _, ok := requested[dependentID]; !ok {
			continue
		}
		task, ok := m.tasks[dependentID]
		if !ok || (workspace != "" && task.Workspace != workspace) {
			continue
		}
		blockers := result[dependentID]
		for dependencyID := range dependencies {
			dependency, exists := m.tasks[dependencyID]
			if !exists || dependency.State == core.TaskMerged {
				continue
			}
			blockers.BlockingTaskIDs = append(blockers.BlockingTaskIDs, dependencyID)
			if core.TaskTerminal(dependency.State) {
				blockers.UnsatisfiableTaskIDs = append(blockers.UnsatisfiableTaskIDs, dependencyID)
			}
		}
		sort.Strings(blockers.BlockingTaskIDs)
		sort.Strings(blockers.UnsatisfiableTaskIDs)
		if len(blockers.BlockingTaskIDs) > 0 {
			result[dependentID] = blockers
		}
	}
	return result, nil
}

func (m *memory) AddTaskDependency(ctx context.Context, request DependencyAdditionRequest) (DependencyAdditionResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return DependencyAdditionResult{}, err
	}
	request.TaskID = strings.TrimSpace(request.TaskID)
	request.DependsOnTaskID = strings.TrimSpace(request.DependsOnTaskID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.TaskID == "" || request.DependsOnTaskID == "" || request.RequestID == "" {
		return DependencyAdditionResult{}, ErrTaskDependencyInvalid
	}
	if request.TaskID == request.DependsOnTaskID {
		return DependencyAdditionResult{}, fmt.Errorf("%w: task cannot depend on itself", ErrTaskDependencyConflict)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	workspace, _ := WorkspaceFromContext(ctx)
	task, ok := m.tasks[request.TaskID]
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return DependencyAdditionResult{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	dependency, ok := m.tasks[request.DependsOnTaskID]
	if !ok || dependency.Workspace != task.Workspace || (workspace != "" && dependency.Workspace != workspace) {
		return DependencyAdditionResult{}, fmt.Errorf("dependency task %s: %w", request.DependsOnTaskID, ErrNotFound)
	}
	actor := ActorFromContext(ctx)
	key := task.Workspace + "\x00" + request.RequestID
	if prior, exists := m.dependencyAdditions[key]; exists {
		if prior.Request != request || prior.Actor != actor {
			return DependencyAdditionResult{}, fmt.Errorf("%w: request_id %s was already used for different dependency addition inputs", ErrTaskDependencyConflict, request.RequestID)
		}
		return DependencyAdditionResult{Task: m.hydrateTaskLocked(task), RequestID: request.RequestID, Added: prior.Added}, nil
	}
	added, err := m.addTaskDependencyLocked(ctx, request, actor, time.Now().UTC())
	if err != nil {
		return DependencyAdditionResult{}, err
	}
	// The fresh audit record is a committed operator dependency action on the
	// task even when the edge already existed (component-operator-notifications
	// invariant 17).
	NoteMutationCommitted(ctx)
	return DependencyAdditionResult{Task: m.hydrateTaskLocked(task), RequestID: request.RequestID, Added: added}, nil
}

// addTaskDependencyLocked checks a fresh dependency addition and writes its
// edge, receipt, event and queue pause. It reports false for an edge that
// already existed, which records only the receipt. The caller holds the store
// mutex and has read the request's receipt.
func (m *memory) addTaskDependencyLocked(ctx context.Context, request DependencyAdditionRequest, actor Actor, now time.Time) (bool, error) {
	task := m.tasks[request.TaskID]
	if core.TaskTerminal(task.State) {
		return false, fmt.Errorf("task %s is not open: %w", request.TaskID, ErrTaskTerminal)
	}
	if core.TaskTerminal(m.tasks[request.DependsOnTaskID].State) {
		return false, fmt.Errorf("dependency task %s is not open: %w", request.DependsOnTaskID, ErrTaskTerminal)
	}
	key := task.Workspace + "\x00" + request.RequestID
	if _, exists := m.dependencies[request.TaskID][request.DependsOnTaskID]; exists {
		m.dependencyAdditions[key] = memoryDependencyAddition{Request: request, Actor: actor}
		return false, nil
	}
	if m.dependencyPathExistsLocked(request.DependsOnTaskID, request.TaskID) {
		return false, fmt.Errorf("%w: %s already reaches %s", ErrTaskDependencyCycle, request.DependsOnTaskID, request.TaskID)
	}
	// A staged copy shares the inner sets, so the edge goes into a new one.
	edges := maps.Clone(m.dependencies[request.TaskID])
	if edges == nil {
		edges = map[string]struct{}{}
	}
	edges[request.DependsOnTaskID] = struct{}{}
	m.dependencies[request.TaskID] = edges
	m.dependencyAdditions[key] = memoryDependencyAddition{Request: request, Actor: actor, Added: true}
	m.appendEventLocked(ctx, core.Event{
		TaskID: request.TaskID, Kind: "task.dependency_added", ActorID: actor.ID, ActorRole: actor.Role, At: now,
		Payload: core.JSONPayload(map[string]any{
			"task_id": request.TaskID, "depends_on_task_id": request.DependsOnTaskID,
			"reason": request.Reason, "request_id": request.RequestID,
		}),
	})
	for id, order := range m.workOrders {
		if order.TaskID != request.TaskID || (order.Stage != core.StageImplement && order.Stage != core.StageVerify) ||
			order.State != core.WorkOrderQueued || !order.QueueBlockedAt.IsZero() {
			continue
		}
		order.QueueBlockedAt = now
		order.Claimable = false
		order.UpdatedAt = now
		m.workOrders[id] = order
	}
	return true, nil
}

func (m *memory) dependencyPathExistsLocked(from, target string) bool {
	seen := map[string]struct{}{}
	pending := []string{from}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if current == target {
			return true
		}
		if _, exists := seen[current]; exists {
			continue
		}
		seen[current] = struct{}{}
		for dependencyID := range m.dependencies[current] {
			pending = append(pending, dependencyID)
		}
	}
	return false
}

func (m *memory) RemoveTaskDependency(ctx context.Context, request DependencyRemovalRequest) (DependencyRemovalResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return DependencyRemovalResult{}, err
	}
	request.TaskID = strings.TrimSpace(request.TaskID)
	request.DependsOnTaskID = strings.TrimSpace(request.DependsOnTaskID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.TaskID == "" || request.DependsOnTaskID == "" || request.RequestID == "" {
		return DependencyRemovalResult{}, ErrTaskDependencyInvalid
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[request.TaskID]
	workspace, _ := WorkspaceFromContext(ctx)
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return DependencyRemovalResult{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	actor := ActorFromContext(ctx)
	key := task.Workspace + "\x00" + request.RequestID
	if prior, exists := m.dependencyRemovals[key]; exists {
		if prior.Request != request || prior.Actor != actor {
			return DependencyRemovalResult{}, fmt.Errorf("%w: request_id %s was already used for different dependency removal inputs", ErrTaskDependencyConflict, request.RequestID)
		}
		return DependencyRemovalResult{Task: m.hydrateTaskLocked(task), RequestID: request.RequestID}, nil
	}
	dependencies := m.dependencies[request.TaskID]
	if dependencies == nil {
		return DependencyRemovalResult{}, fmt.Errorf("%w: %s -> %s", ErrDependencyEdgeNotFound, request.TaskID, request.DependsOnTaskID)
	}
	if _, exists := dependencies[request.DependsOnTaskID]; !exists {
		return DependencyRemovalResult{}, fmt.Errorf("%w: %s -> %s", ErrDependencyEdgeNotFound, request.TaskID, request.DependsOnTaskID)
	}
	delete(dependencies, request.DependsOnTaskID)
	m.dependencyRemovals[key] = memoryDependencyRemoval{Request: request, Actor: actor}
	now := time.Now().UTC()
	m.appendEventLocked(ctx, core.Event{
		TaskID: request.TaskID, Kind: "task.dependency_removed", ActorID: actor.ID, ActorRole: actor.Role, At: now,
		Payload: core.JSONPayload(map[string]any{
			"task_id": request.TaskID, "depends_on_task_id": request.DependsOnTaskID,
			"actor": actor.ID, "reason": request.Reason, "request_id": request.RequestID,
		}),
	})
	m.resumeDependencyQueueClocksLocked(request.TaskID, now)
	NoteMutationCommitted(ctx)
	return DependencyRemovalResult{Task: m.hydrateTaskLocked(task), RequestID: request.RequestID, Removed: true}, nil
}

func (m *memory) CreateTask(ctx context.Context, t core.Task) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.CreateTaskWithDependencies(ctx, t, nil)
}

func (m *memory) CreateTaskWithDependencies(ctx context.Context, t core.Task, dependencyIDs []string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	return m.CreateTaskWithDependenciesAndContext(ctx, t, dependencyIDs, TaskContextInput{})
}

func (m *memory) CreateTaskWithDependenciesAndContext(ctx context.Context, t core.Task, dependencyIDs []string, attached TaskContextInput) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !TaskIntakeBranchFromContext(ctx).Consolidation {
		return m.createTaskWithContextLocked(ctx, t, dependencyIDs, attached, nil)
	}
	// A consolidation task and its crate link are one act, so the creation
	// runs on a staged copy and a failure publishes neither (req-crates
	// AC-7.8).
	staged := m.stageTaskCreationLocked()
	if err := staged.createTaskWithContextLocked(ctx, t, dependencyIDs, attached, nil); err != nil {
		return err
	}
	m.publishTaskCreationLocked(staged)
	return nil
}

func (m *memory) createTaskWithContextLocked(ctx context.Context, t core.Task, dependencyIDs []string, attached TaskContextInput, pinned map[string]int) error {
	attached, err := NormalizeTaskContextInput(attached)
	if err != nil {
		return err
	}
	if err := PrepareTaskPlanState(&t); err != nil {
		return err
	}
	var approver Actor
	if t.IntakePlan != nil && t.IntakePlan.Approved {
		if approver, err = IntakePlanApprover(ActorFromContext(ctx)); err != nil {
			return err
		}
	}
	if _, exists := m.tasks[t.ID]; exists {
		return Refusef("task %s already exists", t.ID)
	}
	// The named crate is validated under the store mutex that closing a crate
	// also holds, so a closed crate never gains a task (component-crates
	// invariants 6 and 7; req-crates AC-2.1).
	// A crate reference with no ID is no crate, as the durable backends read
	// a NULL column.
	crateID := t.TaskCrateID()
	t.Crate = nil
	if crateID != "" {
		if err := m.crateJoinableLocked(t.Workspace, crateID); err != nil {
			return err
		}
		crate := m.crates[memoryScopedKey{workspace: t.Workspace, id: crateID}]
		if err := CheckCrateJoinRepository(crateID, crate.Branch, m.crateRepositoriesLocked(t.Workspace, crateID), t.Repo); err != nil {
			return err
		}
		t.Crate = &core.TaskCrate{ID: crateID}
	}
	intakeBranch := TaskIntakeBranchFromContext(ctx)
	crateKey := memoryScopedKey{workspace: t.Workspace, id: crateID}
	if intakeBranch.Stated() {
		var joined *Crate
		if crateID != "" {
			crate := cloneCrate(m.crates[crateKey])
			joined = &crate
		}
		held := m.crateBranchLocked(t.Workspace, t.Branch, intakeBranch.ConsolidatedCrateID(t))
		if err := CheckTaskIntakeCrateBranch(intakeBranch, t, joined, held); err != nil {
			return err
		}
	}
	// The workspace-scoped intake key is unique, as PostgreSQL's
	// tasks_workspace_intake_key_idx and SingleStore's lock-row claim plus
	// committed-row count enforce. A concurrent retry that loses the race
	// therefore resolves to the winner's task and provenance on every backend (DEC-39).
	if t.IntakeKey != "" {
		for _, existing := range m.tasks {
			if existing.Workspace == t.Workspace && existing.IntakeKey == t.IntakeKey {
				return Refusef("task intake key already exists")
			}
		}
	}
	if other := openTaskHoldingBranch(m.tasks, t.Workspace, t.Repo, t.Branch, t.ID); other != "" {
		return TaskBranchInUseError(t.Branch, other)
	}
	seen := map[string]bool{}
	for _, dependencyID := range dependencyIDs {
		dependencyID = strings.TrimSpace(dependencyID)
		if dependencyID == "" || seen[dependencyID] {
			return NewTaskDependencyError(dependencyID, "empty or duplicate")
		}
		seen[dependencyID] = true
		dependency, ok := m.tasks[dependencyID]
		if !ok {
			return NewTaskDependencyError(dependencyID, "not found")
		}
		if dependency.Workspace != t.Workspace {
			return NewTaskDependencyError(dependencyID, "belongs to another workspace")
		}
		if core.TaskTerminal(dependency.State) {
			return NewTaskDependencyError(dependencyID, "is not open")
		}
	}
	versions, err := m.validateTaskContextLocked(t.Workspace, attached)
	if err != nil {
		return err
	}
	designVersions := versions.Designs
	if pinned != nil {
		designVersions = pinned
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	if t.NextStage == "" && (t.State == core.TaskQueued || t.State == core.TaskClaiming) {
		t.NextStage = core.InitialStage(t.Level)
	}
	if err := ValidateRepositoryInstallTask(t); err != nil {
		return err
	}
	if t.RepositoryInstallAttempt > 0 {
		key := memoryScopedKey{workspace: t.Workspace, id: t.Repo}
		for _, existing := range m.repositoryInstalls[key] {
			if existing.Attempt == t.RepositoryInstallAttempt {
				return fmt.Errorf("repository install attempt already exists")
			}
		}
		if m.repositoryInstalls == nil {
			m.repositoryInstalls = map[memoryScopedKey][]core.RepositoryInstallTask{}
		}
		m.repositoryInstalls[key] = append(m.repositoryInstalls[key], core.RepositoryInstallTask{TaskID: t.ID, Attempt: t.RepositoryInstallAttempt})
	}
	// A task carries no worker reservation: every insert stores hold false,
	// like the durable column default (DEC-125(3); component-persistence).
	t.Hold = false
	intakePlan := t.IntakePlan
	t.IntakePlan = nil
	m.tasks[t.ID] = t
	if len(seen) > 0 {
		m.dependencies[t.ID] = map[string]struct{}{}
		for dependencyID := range seen {
			m.dependencies[t.ID][dependencyID] = struct{}{}
		}
	}
	t.IntakePlan = intakePlan
	m.appendEventLocked(ctx, core.Event{TaskID: t.ID, Kind: "task.created", Payload: TaskCreatedPayload(ctx, t), At: t.CreatedAt})
	if intakeBranch.Consolidation {
		now := time.Now()
		linked, kind, payload := LinkCrateConsolidationTask(cloneCrate(m.crates[crateKey]), t.ID, now)
		m.crates[crateKey] = cloneCrate(linked)
		m.appendEventLocked(ctx, core.Event{Kind: kind, At: CrateTime(now), Payload: payload})
		if err := CrateConsolidationFault(ctx); err != nil {
			return err
		}
	}
	if err := m.recordIntakePlanStateLocked(ctx, t, approver); err != nil {
		return err
	}
	for dependencyID := range seen {
		m.appendEventLocked(ctx, core.Event{TaskID: t.ID, Kind: "task.dependency_added", At: t.CreatedAt,
			Payload: core.JSONPayload(map[string]string{"task_id": t.ID, "depends_on_task_id": dependencyID})})
	}
	for _, id := range attached.RequirementIDs {
		m.appendEventLocked(ctx, core.Event{TaskID: t.ID, Kind: TaskContextRequirementAdded, At: t.CreatedAt,
			Payload: core.JSONPayload(RequirementAttachmentPayload(id, versions.Requirements[id]))})
	}
	for _, id := range attached.DesignIDs {
		m.appendEventLocked(ctx, core.Event{TaskID: t.ID, Kind: TaskContextDesignAdded, At: t.CreatedAt,
			Payload: core.JSONPayload(map[string]any{"id": id, "version": designVersions[id]})})
	}
	return nil
}

// recordIntakePlanStateLocked appends the intake plan-state move and, for a
// task filed with a plan, plan version 1 and any filer approval, inside the
// creating transaction (component-task-lifecycle invariant 20;
// component-plan-state invariants 2 and 3). A plan filed for approval gets
// its risk order in the same act, and a plan the filer approves gets none
// (req-risk-based-review AC-4.7; component-plan-state invariant 9).
func (m *memory) recordIntakePlanStateLocked(ctx context.Context, t core.Task, approver Actor) error {
	m.appendEventLocked(ctx, IntakePlanStateEvent(t))
	if t.IntakePlan == nil {
		return nil
	}
	spec := IntakePlanSpecVersion(t)
	if m.specs == nil {
		m.specs = map[string][]core.SpecVersion{}
	}
	m.specs[t.ID] = append(m.specs[t.ID], spec)
	m.appendEventLocked(ctx, IntakePlanVersionCreatedEvent(spec))
	if !t.IntakePlan.Approved {
		if request, ok := PlanRiskOrderRequest(t, nil, spec.Version, t.CreatedAt); ok {
			if _, _, err := m.createRiskOrderLocked(ctx, t, request); err != nil {
				return err
			}
		}
		return nil
	}
	intervention := IntakePlanApproval(t, approver)
	m.nextReviewID++
	intervention.ID = m.nextReviewID
	if m.interventions == nil {
		m.interventions = map[string][]core.Intervention{}
	}
	m.interventions[t.ID] = append(m.interventions[t.ID], intervention)
	m.appendEventLocked(ctx, InterventionEvent(intervention))
	m.appendEventLocked(ctx, IntakePlanApprovedEvent(spec))
	return nil
}

func (m *memory) validateTaskContextLocked(workspace string, input TaskContextInput) (TaskContextVersions, error) {
	versions := TaskContextVersions{Requirements: map[string]int{}, Designs: map[string]int{}}
	for _, id := range input.RequirementIDs {
		document, ok := m.requirements[memoryScopedKey{workspace: workspace, id: id}]
		if !ok {
			return TaskContextVersions{}, &TaskContextReferenceError{Kind: "requirement", ID: id, Reason: ContextReasonNotFound}
		}
		if err := ValidateContextDocument("requirement", id, document.CurrentVersion, document.Archived); err != nil {
			return TaskContextVersions{}, err
		}
		versions.Requirements[id] = document.CurrentVersion
	}
	for _, id := range input.DesignIDs {
		document, ok := m.systemDesigns[memoryScopedKey{workspace: workspace, id: id}]
		if !ok {
			return TaskContextVersions{}, &TaskContextReferenceError{Kind: "system design", ID: id, Reason: ContextReasonNotFound}
		}
		if err := ValidateContextDocument("system design", id, document.CurrentVersion, document.Archived); err != nil {
			return TaskContextVersions{}, err
		}
		versions.Designs[id] = document.CurrentVersion
	}
	return versions, nil
}

func (m *memory) UpdateTaskContext(ctx context.Context, taskID string, change TaskContextChange) (core.TaskContext, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.TaskContext{}, err
	}
	add, err := NormalizeTaskContextInput(change.Add)
	if err != nil {
		return core.TaskContext{}, err
	}
	remove, err := NormalizeTaskContextInput(change.Remove)
	if err != nil {
		return core.TaskContext{}, err
	}
	m.mu.Lock()
	task, ok := m.tasks[taskID]
	if !ok || task.Workspace != workspaceOrDefault(ctx, "") {
		m.mu.Unlock()
		return core.TaskContext{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if core.TaskTerminal(task.State) {
		m.mu.Unlock()
		return core.TaskContext{}, ErrTaskTerminal
	}
	activeRequirements, activeDesigns := ActiveTaskContextReferences(m.events[taskID])
	versions, err := m.validateTaskContextLocked(task.Workspace, add)
	if err != nil {
		m.mu.Unlock()
		return core.TaskContext{}, err
	}
	for _, id := range remove.RequirementIDs {
		if !activeRequirements[id] {
			m.mu.Unlock()
			return core.TaskContext{}, &TaskContextReferenceError{Kind: "requirement", ID: id, Reason: "is not attached to this task"}
		}
	}
	for _, id := range remove.DesignIDs {
		if activeDesigns[id] == 0 {
			m.mu.Unlock()
			return core.TaskContext{}, &TaskContextReferenceError{Kind: "system design", ID: id, Reason: "is not attached to this task"}
		}
	}
	now := time.Now().UTC()
	for _, id := range add.RequirementIDs {
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextRequirementAdded, At: now, Payload: core.JSONPayload(RequirementAttachmentPayload(id, versions.Requirements[id]))})
	}
	recordedVersions := ActiveTaskContextRequirementVersions(m.events[taskID])
	for _, id := range remove.RequirementIDs {
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextRequirementRemoved, At: now, Payload: core.JSONPayload(RequirementRemovalPayload(id, recordedVersions[id]))})
	}
	for _, id := range add.DesignIDs {
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextDesignAdded, At: now, Payload: core.JSONPayload(map[string]any{"id": id, "version": versions.Designs[id]})})
		activeDesigns[id] = versions.Designs[id]
	}
	for _, id := range remove.DesignIDs {
		version := activeDesigns[id]
		if version == 0 {
			version = versions.Designs[id]
		}
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: TaskContextDesignRemoved, At: now, Payload: core.JSONPayload(map[string]any{"id": id, "version": version})})
	}
	m.mu.Unlock()
	// An empty change appends no event, notes nothing, and is not a
	// committed change when the read fails (component-operator-notifications
	// invariant 17).
	wrote := len(add.RequirementIDs)+len(remove.RequirementIDs)+len(add.DesignIDs)+len(remove.DesignIDs) > 0
	if wrote {
		NoteMutationCommitted(ctx)
	}
	updated, err := TaskContextForTask(ctx, m, taskID)
	if err != nil && wrote {
		return core.TaskContext{}, &TaskContextCommittedError{Err: err}
	}
	return updated, err
}

func (m *memory) AttachSourcedTaskContext(ctx context.Context, taskID string, attachments []SourcedTaskContextAttachment) ([]SourcedTaskContextAttachment, error) {
	if _, err := RequireActor(ctx); err != nil {
		return nil, err
	}
	normalized, err := NormalizeSourcedAttachments(attachments)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok || task.Workspace != workspaceOrDefault(ctx, "") {
		return nil, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if core.TaskTerminal(task.State) {
		return nil, ErrTaskTerminal
	}
	return m.attachSourcedTaskContextLocked(ctx, task.Workspace, taskID, normalized)
}

// attachSourcedTaskContextLocked appends sourced attachments. The caller holds m.mu
// and has already refused a terminal task when that check applies.
func (m *memory) attachSourcedTaskContextLocked(ctx context.Context, workspace, taskID string, attachments []SourcedTaskContextAttachment) ([]SourcedTaskContextAttachment, error) {
	requirements := make([]string, 0)
	designs := make([]string, 0)
	for _, item := range attachments {
		if item.Kind == TaskContextKindRequirement {
			requirements = append(requirements, item.ID)
		} else {
			designs = append(designs, item.ID)
		}
	}
	versions, err := m.validateTaskContextLocked(workspace, TaskContextInput{RequirementIDs: requirements, DesignIDs: designs})
	if err != nil {
		return nil, err
	}
	activeRequirements, activeDesigns := ActiveTaskContextReferences(m.events[taskID])
	appended := make([]SourcedTaskContextAttachment, 0)
	now := time.Now().UTC()
	for _, item := range attachments {
		if SourcedAttachmentActive(activeRequirements, activeDesigns, item) {
			continue
		}
		version := versions.Requirements[item.ID]
		kind := TaskContextRequirementAdded
		if item.Kind == TaskContextKindSystemDesign {
			version = versions.Designs[item.ID]
			kind = TaskContextDesignAdded
			activeDesigns[item.ID] = version
		} else {
			activeRequirements[item.ID] = true
		}
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, Kind: kind, At: now, Payload: core.JSONPayload(SourcedAttachmentPayload(item.Kind, item.ID, version, item.Source, item.Justification))})
		appended = append(appended, item)
	}
	return appended, nil
}

// hydrateAssigneeLocked returns a fresh copy of a stored assignee. A
// connection gains its current name and live read facts from the Companion
// tables under m.mu, so a task, an order, and a claim judge one value
// (component-companions invariants 2 and 10).
func (m *memory) hydrateAssigneeLocked(workspace string, stored *core.TaskAssignee) *core.TaskAssignee {
	assignee := stored.Clone()
	if assignee.IsCompanion() {
		state := CompanionClaimState{}
		if m.companionAssigneeLocked != nil {
			state = m.companionAssigneeLocked(workspace, assignee.CompanionID)
		}
		CompanionAssigneeFacts(assignee, state.Connection, state.Found, state.OwnerEligible)
	}
	return assignee
}

// taskAssigneeLocked is the hydrated assignee of a stored task.
func (m *memory) taskAssigneeLocked(taskID string) *core.TaskAssignee {
	task := m.tasks[taskID]
	return m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
}

func (m *memory) hydrateTaskLocked(task core.Task) core.Task {
	task.Assignee = m.hydrateAssigneeLocked(task.Workspace, task.Assignee)
	if task.Crate != nil {
		crate := *task.Crate
		task.Crate = &crate
	}
	if p, ok := m.pullRequestCloses[task.ID]; ok {
		task.PullRequestClose = &p
		task.PullRequestCloseState = p.State
	}
	task.Dependencies = nil
	task.BlockingTaskIDs = nil
	task.Children = nil
	for dependencyID := range m.dependencies[task.ID] {
		dependency, ok := m.tasks[dependencyID]
		if !ok {
			continue
		}
		task.Dependencies = append(task.Dependencies, core.TaskRelation{
			ID: dependency.ID, Title: dependency.Title, State: dependency.State,
			OriginSpecVersion: dependency.OriginSpecVersion, OriginSubID: dependency.OriginSubID,
		})
		if dependency.State != core.TaskMerged {
			task.BlockingTaskIDs = append(task.BlockingTaskIDs, dependency.ID)
		}
	}
	for _, child := range m.tasks {
		if child.ParentTaskID == task.ID {
			task.Children = append(task.Children, core.TaskRelation{
				ID: child.ID, Title: child.Title, State: child.State,
				OriginSpecVersion: child.OriginSpecVersion, OriginSubID: child.OriginSubID,
			})
		}
	}
	sort.Slice(task.Dependencies, func(i, j int) bool { return task.Dependencies[i].ID < task.Dependencies[j].ID })
	sort.Strings(task.BlockingTaskIDs)
	sort.Slice(task.Children, func(i, j int) bool {
		if task.Children[i].OriginSpecVersion != task.Children[j].OriginSpecVersion {
			return task.Children[i].OriginSpecVersion < task.Children[j].OriginSpecVersion
		}
		return task.Children[i].OriginSubID < task.Children[j].OriginSubID
	})
	return task
}

func (m *memory) GetTask(_ context.Context, id string) (core.Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	if !ok {
		return core.Task{}, fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	if lifecycle, exists := m.github[id]; exists {
		copy := lifecycle
		t.GitHub = &copy
	}
	return m.hydrateTaskLocked(t), nil
}

func (m *memory) ListTasksForRecovery(ctx context.Context, taskIDs []string) (map[string]core.Task, error) {
	out := make(map[string]core.Task, len(taskIDs))
	if len(taskIDs) == 0 {
		return out, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace, scoped := WorkspaceFromContext(ctx)
	for _, id := range taskIDs {
		task, ok := m.tasks[id]
		if !ok || (scoped && workspace != "" && task.Workspace != workspace) {
			return nil, fmt.Errorf("%w: task %s", ErrNotFound, id)
		}
		out[id] = core.Task{
			ID: task.ID, State: task.State, NextStage: task.NextStage, RecoveryStage: task.RecoveryStage,
			SetupContract: task.SetupContract, ApprovalStale: task.ApprovalStale,
			ReviewedHeadSHA: task.ReviewedHeadSHA, RefreshHeadSHA: task.RefreshHeadSHA,
			PolishFastCloseActive: task.PolishFastCloseActive, PolishFallbackDelta: task.PolishFallbackDelta, PolishHeadSHA: task.PolishHeadSHA,
		}
	}
	return out, nil
}

// GetTaskByIntakeKey finds the task that holds an intake key. A key is unique
// per workspace (CreateTask), so a context that names a workspace reads only
// that workspace's tasks, as the PostgreSQL and SingleStore readers do; an
// unscoped read keeps matching any workspace.
func (m *memory) GetTaskByIntakeKey(ctx context.Context, key string) (core.Task, bool, error) {
	selected, scoped := WorkspaceFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, task := range m.tasks {
		if scoped && selected != "" && task.Workspace != selected {
			continue
		}
		if key != "" && task.IntakeKey == key {
			if lifecycle, exists := m.github[task.ID]; exists {
				copy := lifecycle
				task.GitHub = &copy
			}
			return m.hydrateTaskLocked(task), true, nil
		}
	}
	return core.Task{}, false, nil
}

func (m *memory) ListTasks(_ context.Context) ([]core.Task, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]core.Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		if lifecycle, exists := m.github[t.ID]; exists {
			copy := lifecycle
			t.GitHub = &copy
		}
		out = append(out, m.hydrateTaskLocked(t))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// ListBlueprintPage selects a parent only through a child of its own
// workspace, as the SQL backends do, and hydrates the page's tasks only.
func (m *memory) ListBlueprintPage(ctx context.Context, page PageQuery) ([]core.Task, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	type anchor struct {
		id        string
		createdAt time.Time
	}
	children := map[string][]core.TaskRelation{}
	selected := []anchor{}
	for _, child := range m.tasks {
		parent, ok := m.tasks[child.ParentTaskID]
		if !ok || child.Workspace != parent.Workspace || !memoryTaskInScope(parent, workspace) {
			continue
		}
		if len(children[parent.ID]) == 0 {
			selected = append(selected, anchor{id: parent.ID, createdAt: parent.CreatedAt})
		}
		children[parent.ID] = append(children[parent.ID], core.TaskRelation{
			ID: child.ID, Title: child.Title, State: child.State,
			OriginSpecVersion: child.OriginSpecVersion, OriginSubID: child.OriginSubID,
		})
	}
	window, total := memoryWindow(page, selected, func(a, b anchor) int {
		return cmp.Or(b.createdAt.Compare(a.createdAt), cmp.Compare(a.id, b.id))
	})
	out := make([]core.Task, len(window))
	for i, key := range window {
		task := m.tasks[key.id]
		if lifecycle, exists := m.github[key.id]; exists {
			task.GitHub = &lifecycle
		}
		task = m.hydrateTaskLocked(task)
		task.Children = children[key.id]
		slices.SortFunc(task.Children, func(a, b core.TaskRelation) int {
			return cmp.Or(cmp.Compare(a.OriginSpecVersion, b.OriginSpecVersion), cmp.Compare(a.OriginSubID, b.OriginSubID), cmp.Compare(a.ID, b.ID))
		})
		out[i] = task
	}
	return out, total, nil
}

// ListTasksFiltered omits task bodies but retains frozen policy, matching the
// SQL list column sets (component-web-task-surfaces invariant 15).
func (m *memory) ListTasksFiltered(ctx context.Context, filter TaskFilter) ([]core.Task, error) {
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	if !filter.Active() {
		tasks, err := m.ListTasks(ctx)
		if err != nil {
			return nil, err
		}
		clearListTaskDetail(tasks)
		return tasks, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]core.Task, 0, len(m.tasks))
	for _, t := range m.tasks {
		if !m.taskMatchesFilterLocked(t, filter) {
			continue
		}
		if lifecycle, exists := m.github[t.ID]; exists {
			copy := lifecycle
			t.GitHub = &copy
		}
		out = append(out, m.hydrateTaskLocked(t))
	}
	clearListTaskDetail(out)
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (m *memory) ListTasksFilteredWithoutBody(ctx context.Context, filter TaskFilter) ([]core.Task, error) {
	return m.ListTasksFiltered(ctx, filter)
}

// clearListTaskDetail drops the one column a list read does not select: the
// task body. The frozen policy snapshot stays, because the next-action
// projection over these rows reads SetupContract.Risk
// (req-operator-next-action AC-1.7, AC-2.7; DEC-61).
func clearListTaskDetail(tasks []core.Task) {
	for i := range tasks {
		tasks[i].Body = ""
	}
}

// taskMatchesFilterLocked evaluates the shared surface predicate. The Postgres
// store expresses the same members in SQL; the two must agree, so the fixtures
// in storetest exercise both through one table.
func (m *memory) taskMatchesFilterLocked(task core.Task, filter TaskFilter) bool {
	if filter.Open && (core.TaskTerminal(task.State) || m.taskHasChildrenLocked(task)) {
		return false
	}
	if filter.ExcludeBlueprintAnchors && m.taskHasChildrenLocked(task) {
		return false
	}
	if len(filter.States) > 0 && !slices.Contains(filter.States, task.State) {
		return false
	}
	if len(filter.PlanStates) > 0 && !slices.Contains(filter.PlanStates, task.PlanState) {
		return false
	}
	if filter.Crate != "" && task.TaskCrateID() != filter.Crate {
		return false
	}
	if filter.NoCrate && task.TaskCrateID() != "" {
		return false
	}
	if filter.Stale && !m.taskStaleLocked(task) {
		return false
	}
	if len(filter.Repositories) > 0 && !slices.Contains(filter.Repositories, task.Repo) {
		return false
	}
	if filter.Assignee != "" {
		if filter.Assignee == "unassigned" {
			if task.Assignee != nil {
				return false
			}
		} else if task.Assignee == nil || task.Assignee.AssigneeID() != filter.Assignee {
			return false
		}
	}
	if needle := strings.ToLower(filter.Query); needle != "" {
		matched := false
		for _, field := range []string{task.Title, task.ID, task.Source, task.Branch} {
			matched = matched || strings.Contains(strings.ToLower(field), needle)
		}
		if !matched {
			return false
		}
	}
	if !filter.UpdatedFrom.IsZero() || !filter.UpdatedTo.IsZero() {
		updated := m.taskLastActivityLocked(task)
		if !filter.UpdatedFrom.IsZero() && updated.Before(filter.UpdatedFrom) {
			return false
		}
		if !filter.UpdatedTo.IsZero() && !updated.Before(filter.UpdatedTo) {
			return false
		}
	}
	if !filter.CreatedFrom.IsZero() || !filter.CreatedTo.IsZero() {
		if !filter.CreatedFrom.IsZero() && task.CreatedAt.Before(filter.CreatedFrom) {
			return false
		}
		if !filter.CreatedTo.IsZero() && !task.CreatedAt.Before(filter.CreatedTo) {
			return false
		}
	}
	if len(filter.ServesRequirementIDs) > 0 || len(filter.GoverningDesignIDs) > 0 {
		requirements, designs := ActiveTaskContextReferences(ChronologicalTaskEvents(m.events[task.ID]))
		if len(filter.ServesRequirementIDs) > 0 {
			matched := false
			for _, id := range filter.ServesRequirementIDs {
				matched = matched || requirements[id]
			}
			if !matched {
				return false
			}
		}
		if len(filter.GoverningDesignIDs) > 0 {
			matched := false
			for _, id := range filter.GoverningDesignIDs {
				_, attached := designs[id]
				matched = matched || attached
			}
			if !matched {
				return false
			}
		}
	}
	return true
}

// taskHasChildrenLocked reports whether the task is a blueprint anchor: some
// task names it as its parent, as hydrateTaskLocked's Children read.
func (m *memory) taskHasChildrenLocked(task core.Task) bool {
	for _, child := range m.tasks {
		if child.ParentTaskID == task.ID {
			return true
		}
	}
	return false
}

// taskLastActivityLocked is the instant the surfaces label "Updated": the time
// of the task's newest event by (at, id) that is not a history correction, or
// its creation time until one arrives. It is the same instant ListActivityMarkers reports as LastEventAt.
func (m *memory) taskLastActivityLocked(task core.Task) time.Time {
	if latest, ok := latestTaskActivity(m.events[task.ID]); ok {
		return latest.At
	}
	return task.CreatedAt
}

func (m *memory) ListTaskOperations(ctx context.Context, query TaskOperationsQuery) (TaskOperationsPage, error) {
	if err := query.Validate(); err != nil {
		return TaskOperationsPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	workspace := workspaceOrDefault(ctx, "")
	tasks := make([]core.Task, 0, len(m.tasks))
	for _, task := range m.tasks {
		if task.Workspace != workspace || !m.taskMatchesFilterLocked(task, query.TaskFilter) {
			continue
		}
		if lifecycle, exists := m.github[task.ID]; exists {
			copy := lifecycle
			task.GitHub = &copy
		}
		tasks = append(tasks, m.hydrateTaskLocked(task))
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].ID < tasks[j].ID
		}
		return tasks[i].CreatedAt.After(tasks[j].CreatedAt)
	})
	page := TaskOperationsPage{Total: len(tasks), Events: map[string][]core.Event{}, Plans: map[string]core.SpecVersion{}}
	start := query.Offset
	if start > len(tasks) {
		start = len(tasks)
	}
	end := len(tasks)
	if query.Limit > 0 && start+query.Limit < end {
		end = start + query.Limit
	}
	page.Tasks = append([]core.Task(nil), tasks[start:end]...)
	m.taskOperationsDetailsLocked(query, &page)
	return page, nil
}

// taskOperationsDetailsLocked fills the operations events and latest plans of
// the page's tasks for ListTaskOperations. The plan entry states metadata
// unless the caller asked for plan text, so every backend answers a list read
// alike (component-persistence, Metrics and database read accounting).
func (m *memory) taskOperationsDetailsLocked(query TaskOperationsQuery, page *TaskOperationsPage) {
	for _, task := range page.Tasks {
		for _, event := range m.events[task.ID] {
			if taskOperationsEventKind(event.Kind) {
				page.Events[task.ID] = append(page.Events[task.ID], event)
			}
		}
		if versions := m.specs[task.ID]; len(versions) > 0 {
			latest := versions[len(versions)-1]
			if !query.IncludePlanText {
				latest = ListPlanMetadata(latest)
			}
			page.Plans[task.ID] = latest
		}
	}
}

// ListPlanMetadata states one plan version's metadata and no text, matching
// the columns a metadata-only plan read selects.
func ListPlanMetadata(plan core.SpecVersion) core.SpecVersion {
	return core.SpecVersion{
		TaskID:     plan.TaskID,
		Version:    plan.Version,
		Approved:   plan.Approved,
		LegacyGate: plan.LegacyGate,
		CreatedAt:  plan.CreatedAt,
		ApprovedAt: plan.ApprovedAt,
	}
}

func (m *memory) ListTaskPage(ctx context.Context, query TaskOperationsQuery) (TaskPage, error) {
	page, err := m.ListTaskOperations(ctx, query)
	return TaskPage{Tasks: page.Tasks, Total: page.Total}, err
}

func (m *memory) ListCallerAttentionTaskPage(ctx context.Context, query CallerAttentionQuery) (TaskPage, error) {
	if err := query.Validate(); err != nil {
		return TaskPage{}, err
	}
	tasks, err := m.ListTasksFiltered(ctx, TaskFilter{Assignee: query.UserID})
	if err != nil {
		return TaskPage{}, err
	}
	candidates := make([]core.Task, 0, len(tasks))
	for _, task := range tasks {
		// The caller's own member arm only: the filter also matches a
		// connection ID (component-task-lifecycle invariant 26).
		if core.TaskTerminal(task.State) || core.BlueprintAnchor(task) || task.Assignee == nil || task.Assignee.UserID != query.UserID {
			continue
		}
		candidates = append(candidates, task)
	}
	projected, err := ReadNextActions(ctx, m, candidates, NextActionOptions{})
	if err != nil {
		return TaskPage{}, err
	}
	attention := make([]core.Task, 0, len(candidates))
	for _, task := range candidates {
		if TaskNeedsAttention(projected[task.ID]) {
			attention = append(attention, task)
		}
	}
	page := TaskPage{Total: len(attention)}
	start := min(query.Offset, len(attention))
	end := min(start+query.Limit, len(attention))
	page.Tasks = append([]core.Task(nil), attention[start:end]...)
	return page, nil
}

func taskOperationsEventKind(kind string) bool {
	switch kind {
	case TaskContextRequirementAdded, TaskContextRequirementRemoved, TaskContextDesignAdded, TaskContextDesignRemoved, "task.state_changed":
		return true
	default:
		return false
	}
}

func (m *memory) SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidForCommand(id, taskops.SetAssigneeCommand) {
		return core.Task{}, fmt.Errorf("task assignment requires a valid taskops lease")
	}
	target, err := NormalizeAssigneeTarget(assigneeUserID, assigneeCompanionID)
	if err != nil {
		return core.Task{}, err
	}
	// The assignment takes the task's side-effect lock before m.mu, as a
	// claim does, so an assignment and a claim of the task are serialized
	// on one order (component-persistence invariant 7).
	m.mu.RLock()
	_, exists := m.tasks[id]
	m.mu.RUnlock()
	if !exists {
		return core.Task{}, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	workspace, _ := WorkspaceFromContext(ctx)
	var result core.Task
	err = m.withTaskSideEffectLock(ctx, workspace, id, func(locked context.Context) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		var assignErr error
		result, assignErr = m.setTaskAssigneeLocked(locked, id, target)
		return assignErr
	})
	return result, err
}

func (m *memory) setTaskAssigneeLocked(ctx context.Context, id string, target *core.TaskAssignee) (core.Task, error) {
	task, ok := m.tasks[id]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	companionName := ""
	switch {
	case target.IsCompanion():
		// The connection is read and checked under the same hold that
		// writes the assignment, so a revoke that committed first refuses
		// it (component-companions invariant 10).
		state := CompanionClaimState{}
		if m.companionAssigneeLocked != nil {
			state = m.companionAssigneeLocked(task.Workspace, target.CompanionID)
		}
		if err := CompanionAssigneeRefusal(state.Connection, state.Found, task.Workspace, target.CompanionID); err != nil {
			return core.Task{}, err
		}
		companionName = state.Connection.Name
	case target != nil:
		key := memoryScopedKey{workspace: task.Workspace, id: target.UserID}
		if !m.workspaceMembers[key] {
			return core.Task{}, fmt.Errorf("assignee %s is not an active member of workspace %s: %w", target.UserID, task.Workspace, ErrAssigneeNotMember)
		}
		role := m.workspaceMemberRoles[key]
		if role == "" {
			role = core.WorkspaceRoleContributor
		}
		if !core.RoleAllows(role, core.CapabilityClaimWork) {
			return core.Task{}, fmt.Errorf("assignee %s role %s lacks %s capability in workspace %s: %w", target.UserID, role, core.CapabilityClaimWork, task.Workspace, ErrAssigneeLacksCapability)
		}
	}
	if task.Assignee.SameIdentity(target) {
		taskops.NoteUnchangedAssignment(ctx)
		return m.hydrateTaskLocked(task), nil
	}
	task.Assignee = target.Clone()
	m.tasks[id] = task
	kind, payload := AssignmentEventPayload(target, companionName)
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: kind, Payload: core.JSONPayload(payload)})
	return m.hydrateTaskLocked(task), nil
}

func (m *memory) UpdateTaskClassification(ctx context.Context, id, class string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	task.Class = class
	m.tasks[id] = task
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "task.classified", Payload: core.JSONPayload(map[string]any{"class": class})})
	return nil
}

func (m *memory) EnsureTaskEnqueued(_ context.Context, id string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, ok := m.tasks[id]
	if !ok {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if task.State != core.TaskQueued {
		return fmt.Errorf("task %s is not queued", id)
	}
	// Same rule as the durable backends: a held stage is moved through its
	// order, not a task redispatch (component-durable-queue; DEC-62).
	orders := make([]core.WorkOrder, 0)
	for _, order := range m.workOrders {
		if order.TaskID == id {
			orders = append(orders, order)
		}
	}
	sortWorkOrders(orders)
	if holding, held := core.WorkOrderHoldsStage(orders, task.NextStage); held {
		return fmt.Errorf("%w: task %s waits on work order %s", ErrTaskHeldByWorkOrder, id, holding.ID)
	}
	return nil
}

func (m *memory) CreateJob(ctx context.Context, j core.Job) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[j.TaskID]; !ok {
		return fmt.Errorf("task %s: %w", j.TaskID, ErrNotFound)
	}
	if _, _, ok := m.findJobLocked(j.ID); ok {
		return fmt.Errorf("%w: job %s already exists", ErrDispatchJobConflict, j.ID)
	}
	m.jobs[j.TaskID] = append(m.jobs[j.TaskID], j)
	m.appendEventLocked(ctx, core.Event{TaskID: j.TaskID, JobID: j.ID, Kind: "job.created", Payload: core.JSONPayload(j)})
	return nil
}

func (m *memory) UpdateJob(ctx context.Context, j core.Job) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A bound claim act updates only the job of the order it was judged for
	// (component-mcp-protocol v48 invariant 8).
	if err := m.claimBindingRefusalLocked(ctx, j.TaskID, j.ID); err != nil {
		return err
	}
	jobs := m.jobs[j.TaskID]
	for i := range jobs {
		if jobs[i].ID == j.ID {
			if err := ValidateJobTransition(jobs[i].State, j.State); err != nil {
				return err
			}
			jobs[i] = j
			m.jobs[j.TaskID] = jobs
			m.appendEventLocked(ctx, core.Event{TaskID: j.TaskID, JobID: j.ID, Kind: "job.updated", Payload: core.JSONPayload(j)})
			return nil
		}
	}
	return fmt.Errorf("job %s not found", j.ID)
}

func (m *memory) ListJobs(_ context.Context, taskID string) ([]core.Job, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	jobs := append(make([]core.Job, 0, len(m.jobs[taskID])), m.jobs[taskID]...)
	sortJobs(jobs)
	return jobs, nil
}

func (m *memory) GetLatestJob(_ context.Context, taskID string) (core.Job, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	jobs := append([]core.Job(nil), m.jobs[taskID]...)
	if len(jobs) == 0 {
		return core.Job{}, false, nil
	}
	sortJobs(jobs)
	return jobs[len(jobs)-1], true, nil
}

func (m *memory) CreateIntervention(ctx context.Context, intervention core.Intervention) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createInterventionLocked(ctx, intervention)
}

func (m *memory) createInterventionLocked(ctx context.Context, intervention core.Intervention) error {
	_, ok := m.tasks[intervention.TaskID]
	if !ok {
		return fmt.Errorf("task %s: %w", intervention.TaskID, ErrNotFound)
	}
	if !intervention.Action.Valid() {
		return fmt.Errorf("invalid intervention action %q", intervention.Action)
	}
	if intervention.JobID != "" {
		job, _, ok := m.findJobLocked(intervention.JobID)
		if !ok || job.TaskID != intervention.TaskID {
			return fmt.Errorf("job %s does not belong to task %s", intervention.JobID, intervention.TaskID)
		}
	}
	actor := ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = time.Now().UTC()
	}
	m.nextReviewID++
	intervention.ID = m.nextReviewID
	m.interventions[intervention.TaskID] = append(m.interventions[intervention.TaskID], intervention)
	m.appendEventLocked(ctx, core.Event{
		TaskID:    intervention.TaskID,
		JobID:     intervention.JobID,
		Kind:      "intervention." + string(intervention.Action),
		ActorID:   intervention.ActorID,
		ActorRole: intervention.ActorRole,
		Payload: core.JSONPayload(map[string]any{
			"reason_code": intervention.ReasonCode,
			"comment":     intervention.Comment,
		}),
		At: intervention.At,
	})
	return nil
}

func (m *memory) RequestChangesCommand(ctx context.Context, lease taskops.TaskLease, request taskops.RequestChanges) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidForCommand(request.TaskID, taskops.RequestChangesCommand) {
		return core.Task{}, fmt.Errorf("request changes requires a valid taskops lease")
	}
	if strings.TrimSpace(request.Feedback) == "" {
		return core.Task{}, fmt.Errorf("feedback is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[request.TaskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	if !AtMergeGate(task, m.events[task.ID]) {
		return core.Task{}, NotAtMergeGateError(task)
	}
	if request.JobID != "" {
		job, _, found := m.findJobLocked(request.JobID)
		if !found || job.TaskID != task.ID || job.Stage != core.StageReview {
			return core.Task{}, fmt.Errorf("review job %s does not belong to task %s", request.JobID, task.ID)
		}
	}
	actor := ActorFromContext(ctx)
	if actor.Role != core.ActorUser && actor.Role != core.ActorHuman {
		return core.Task{}, fmt.Errorf("request changes requires a user actor")
	}
	count, window := m.bounceCountsLocked(task.ID)
	plan := PlanChangesRequested(ChangesRequestedInput{
		TaskID: task.ID, JobID: request.JobID, ActorID: actor.ID, ActorRole: actor.Role,
		ReasonCode: UserRequestChangesReason, Feedback: request.Feedback, Source: UserRequestChangesSource,
		Count: count + 1, Window: window + 1, MaxBounces: request.MaxBounces, ReviewPolicy: FrozenReviewPolicySummaryFor(task.SetupContract),
		Requeue: core.TaskInterventionRedirect, EnforceLimit: true,
	})
	return m.applyChangesRequestedLocked(ctx, task, actor, plan)
}

func (m *memory) bounceCountsLocked(taskID string) (count, window int) {
	for _, event := range m.events[taskID] {
		if event.Kind == "pipeline.bounced" {
			count++
		}
	}
	return count, m.countEventsSinceHumanInterventionLocked(taskID, "pipeline.bounced")
}

// applyChangesRequestedLocked writes a person's request for changes: the
// intervention, its events, and the transition that the plan chose.
func (m *memory) applyChangesRequestedLocked(ctx context.Context, task core.Task, actor core.Actor, plan ChangesRequestedPlan) (core.Task, error) {
	state, err := core.TransitionTask(task.State, plan.Command)
	if err != nil {
		return core.Task{}, err
	}
	m.nextReviewID++
	plan.Intervention.ID = m.nextReviewID
	m.interventions[task.ID] = append(m.interventions[task.ID], plan.Intervention)
	for _, event := range plan.Events {
		m.appendEventLocked(ctx, event)
	}
	fromState, fromStage := task.State, task.NextStage
	task.State, task.NextStage, task.RecoveryStage = state, plan.NextStage, plan.Recovery
	task.GateKind = core.GateKindFor(state, plan.Command)
	m.tasks[task.ID] = task
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "task.state_changed", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": plan.Command})})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "pipeline.transition_decided", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": plan.NextStage, "recovery_stage": plan.Recovery, "state": state})})
	return task, nil
}

func (m *memory) RejectKitChangeCommand(ctx context.Context, lease taskops.TaskLease, request taskops.KitChangeRejection) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	actor, err := PrepareVerificationKitRejection(ctx, request)
	if err != nil {
		return core.Task{}, err
	}
	if !lease.ValidForCommand(request.TaskID, taskops.RejectKitChangeCommand) {
		return core.Task{}, fmt.Errorf("kit change rejection requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[request.TaskID]
	if workspace, scoped := WorkspaceFromContext(ctx); !ok || scoped && workspace != "" && task.Workspace != workspace {
		return core.Task{}, fmt.Errorf("task %s: %w", request.TaskID, ErrNotFound)
	}
	if request.JobID != "" {
		job, _, found := m.findJobLocked(request.JobID)
		if !found || job.TaskID != task.ID || job.Stage != core.StageReview {
			return core.Task{}, fmt.Errorf("review job %s does not belong to task %s", request.JobID, task.ID)
		}
	}
	count, window := m.bounceCountsLocked(task.ID)
	plan, err := PlanVerificationKitRejection(task, m.kitChangeEventsLocked(task.ID), actor, request, count, window)
	if err != nil {
		return core.Task{}, err
	}
	// The approval belongs to content that a person refused, so nothing can
	// merge on it later.
	task.ApprovedHeadSHA, task.ApprovalStale, task.CheckStatusDeadline = "", false, nil
	return m.applyChangesRequestedLocked(ctx, task, actor, plan)
}

func (m *memory) CancelTaskCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(intervention.TaskID) {
		return core.Task{}, fmt.Errorf("task cancellation requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancelTaskLocked(ctx, intervention)
}

// MergeTaskAtGateCommand is the volatile reference for the one-act gate merge
// (DEC-64(1,7); component-task-lifecycle). Every refusal is checked before the
// first write so the in-memory ledger stays all-or-nothing like the durable
// stores' single transaction.
func (m *memory) MergeTaskAtGateCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(intervention.TaskID) {
		return core.Task{}, fmt.Errorf("gate merge requires a valid taskops lease")
	}
	if err := core.ValidateGateMerge(intervention, approvedHead, confirmed); err != nil {
		return core.Task{}, err
	}
	approvedHead = strings.TrimSpace(approvedHead)
	ctx = withStableDecisionPolicy(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[intervention.TaskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", intervention.TaskID, ErrNotFound)
	}
	if _, err := core.TransitionGateMerge(task.State, task.GateKind); err != nil {
		return core.Task{}, err
	}
	if !m.verifyReviewReadyLocked(task) {
		return core.Task{}, fmt.Errorf("verification is required before approval or merge")
	}
	// The durable stores reject a NUL audit actor at the event insert and roll
	// back; the reference refuses the same input domain before any write.
	actor := ActorFromContext(ctx)
	if strings.ContainsRune(actor.ID, 0) || strings.ContainsRune(intervention.ActorID, 0) || strings.ContainsRune(confirmed.ActorID, 0) {
		return core.Task{}, fmt.Errorf("audit actor contains NUL")
	}
	if intervention.JobID != "" {
		if job, _, found := m.findJobLocked(intervention.JobID); !found || job.TaskID != intervention.TaskID {
			return core.Task{}, fmt.Errorf("job %s does not belong to task %s", intervention.JobID, intervention.TaskID)
		}
	}
	if final != nil {
		// The final approval is checked against the head this act binds,
		// before the first write, so a refused one leaves the ledger as it was.
		bound := task
		bound.ReviewedHeadSHA, bound.ApprovedHeadSHA = approvedHead, approvedHead
		if _, err := PrepareFinalTaskApproval(bound, core.TaskInterventionMerge, *final, time.Now()); err != nil {
			return core.Task{}, err
		}
	}
	if err := m.taskDecisionMergeRefusalLocked(ctx, task, core.TaskMerged, true); err != nil {
		return core.Task{}, err
	}
	if err := m.createInterventionLocked(ctx, intervention); err != nil {
		return core.Task{}, err
	}
	task = m.tasks[task.ID]
	task.ReviewedHeadSHA, task.ApprovedHeadSHA, task.ApprovalStale = approvedHead, approvedHead, false
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
	m.tasks[task.ID] = task
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": task.ID, "approved_head": approvedHead})})
	m.appendEventLocked(ctx, confirmed)
	return m.applyTaskCommandLocked(ctx, task.ID, taskops.Command{Kind: core.TaskInterventionMerge, FinalApproval: final})
}

func (m *memory) cancelTaskLocked(ctx context.Context, intervention core.Intervention) (core.Task, error) {
	task, ok := m.tasks[intervention.TaskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", intervention.TaskID, ErrNotFound)
	}
	if core.TaskTerminal(task.State) {
		return core.Task{}, ErrTaskTerminal
	}
	if strings.TrimSpace(intervention.ReasonCode) == "" || intervention.Action != core.InterventionCancel {
		return core.Task{}, fmt.Errorf("cancel intervention requires a reason")
	}
	taskState, err := core.TransitionTask(task.State, core.TaskCancel)
	if err != nil {
		return core.Task{}, err
	}
	actor := ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = time.Now().UTC()
	}
	// The durable stores reject a NUL audit actor at the event insert and roll
	// back; the reference refuses the same input before its first write
	// (DEC-39; component-task-lifecycle).
	if strings.ContainsRune(actor.ID, 0) || strings.ContainsRune(intervention.ActorID, 0) {
		return core.Task{}, fmt.Errorf("audit actor contains NUL")
	}
	m.nextReviewID++
	intervention.ID = m.nextReviewID
	m.interventions[task.ID] = append(m.interventions[task.ID], intervention)
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: intervention.JobID, Kind: "intervention.cancel", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At})

	cancelled := m.cancelTaskWorkOrdersLocked(ctx, task.ID, core.TaskCancel, intervention.ActorID, intervention.ActorRole, intervention.At)
	from := task.State
	task.State, task.NextStage, task.RecoveryStage = taskState, "", ""
	task.GateKind = core.GateKindFor(taskState, core.TaskCancel)
	m.tasks[task.ID] = task
	m.deleteProposedTaskContextLocked(task.ID)
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "task.state_changed", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"from": from, "to": taskState, "command": core.TaskCancel}), At: intervention.At})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "task.cancelled", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"actor": intervention.ActorID, "reason": intervention.ReasonCode, "comment": intervention.Comment, "from": from, "cancelled_work_orders": cancelled}), At: intervention.At})
	m.recordDependencyOutcomeLocked(ctx, task.ID, taskState, intervention.At)
	return task, SettleTaskDecisions(ctx, m.decisionRowsLocked(ctx), task.ID, taskState, false)
}

// cancelTaskWorkOrdersLocked is the terminal sweep: every order of the task
// that is not completed or cancelled moves to cancelled under order.cancel,
// loses its claim, has retry suppressed, fails its job, and records one
// work_order.cancelled event. Cancellation and every other edge into merged or
// closed share it (component-task-lifecycle "Terminal retirement of work
// orders"; req-task-lifecycle-and-queue AC-8.1).
func (m *memory) cancelTaskWorkOrdersLocked(ctx context.Context, taskID string, taskCommand core.TaskCommand, actorID string, actorRole core.ActorRole, at time.Time) []string {
	return m.cancelWorkOrdersLocked(ctx, taskID, func(core.WorkOrder) bool { return true }, core.TaskTerminalSuppressionReason,
		func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage {
			return TerminalSweepPayload(id, attemptID, sessionID, from, taskCommand)
		}, actorID, actorRole, at)
}

// cancelWorkOrdersLocked retires every unfinished order of the task that
// selected admits. The terminal sweep selects all of them; a fail-fast review
// settlement selects the unfinished seats of the settled round.
func (m *memory) cancelWorkOrdersLocked(ctx context.Context, taskID string, selected func(core.WorkOrder) bool, reason string, payload func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage, actorID string, actorRole core.ActorRole, at time.Time) []string {
	ids := make([]string, 0)
	for id, order := range m.workOrders {
		if order.TaskID != taskID || order.State == core.WorkOrderCompleted || order.State == core.WorkOrderCancelled || !selected(order) {
			continue
		}
		if _, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdCancel); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		order := m.workOrders[id]
		from, attemptID, sessionID := order.State, order.AttemptID, order.SessionID
		if attemptID != "" {
			order.LastAttemptID = attemptID
			clearActiveAttempt(&order)
		}
		if from == core.WorkOrderClaimed {
			order.LastAttemptOutcome = core.WorkOrderOutcomeCancelled
		}
		order.State, order.Claimable, order.UpdatedAt = core.WorkOrderCancelled, false, at
		order.RetrySuppressed, order.RetrySuppressionReason, order.NextRetryAt = true, reason, time.Time{}
		m.workOrders[id] = order
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: order.JobID, Kind: "work_order.cancelled", ActorID: actorID, ActorRole: actorRole, Payload: payload(id, attemptID, sessionID, from), At: at})
		if jobs := m.jobs[taskID]; len(jobs) != 0 {
			for i := range jobs {
				if jobs[i].ID == order.JobID && jobs[i].State != core.JobDone {
					jobs[i].State, jobs[i].EndedAt = core.JobFailed, at
				}
			}
			m.jobs[taskID] = jobs
		}
	}
	return ids
}

func (m *memory) ListInterventions(_ context.Context, taskID string) ([]core.Intervention, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	items := append(make([]core.Intervention, 0, len(m.interventions[taskID])), m.interventions[taskID]...)
	sort.Slice(items, func(i, j int) bool {
		if items[i].At.Equal(items[j].At) {
			return items[i].ID < items[j].ID
		}
		return items[i].At.Before(items[j].At)
	})
	return items, nil
}

func (m *memory) findJobLocked(id string) (core.Job, int, bool) {
	for _, jobs := range m.jobs {
		for i, job := range jobs {
			if job.ID == id {
				return job, i, true
			}
		}
	}
	return core.Job{}, 0, false
}

func sortJobs(jobs []core.Job) {
	sort.SliceStable(jobs, func(i, j int) bool {
		if jobs[i].StartedAt.IsZero() != jobs[j].StartedAt.IsZero() {
			return !jobs[i].StartedAt.IsZero()
		}
		if jobs[i].StartedAt.IsZero() {
			return false
		}
		if jobs[i].StartedAt.Equal(jobs[j].StartedAt) {
			return jobs[i].ID < jobs[j].ID
		}
		return jobs[i].StartedAt.Before(jobs[j].StartedAt)
	})
}
