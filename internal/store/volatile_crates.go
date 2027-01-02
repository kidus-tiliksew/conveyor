package store

import (
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ CrateStore = (*memory)(nil)

// CreateCrate implements CrateStore. The store mutex holds the validation,
// the record, and its one crate.created event together, so a refusal records
// nothing (component-crates invariants 4, 5, and 8).
func (m *memory) CreateCrate(ctx context.Context, input CrateInput) (Crate, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return Crate{}, err
	}
	input, err = NormalizeCrateInput(input)
	if err != nil {
		return Crate{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.validateTaskContextLocked(workspace, TaskContextInput{RequirementIDs: input.RequirementIDs}); err != nil {
		return Crate{}, err
	}
	crate := Crate{
		ID: NewCrateID(), Workspace: workspace, Name: input.Name, TargetDate: input.TargetDate, Branch: input.Branch, State: CrateOpen,
		CreatedBy: actor.ID, CreatedAt: CrateTime(time.Now()), RequirementIDs: append([]string{}, input.RequirementIDs...),
	}
	if input.AutoBranch && input.Branch == nil {
		// The store mutex is the workspace crate-branch lock here: the
		// collision read and the insert below hold it together, so two
		// creations never take the same generated branch (req-crates
		// AC-7.5; component-crates invariant 43).
		var taken []string
		for scoped, existing := range m.crates {
			if scoped.workspace == workspace && existing.Branch != nil {
				taken = append(taken, *existing.Branch)
			}
		}
		if crate.Branch, err = ResolveAutoCrateBranch(crate.Name, crate.ID, taken, input.BaseBranches); err != nil {
			return Crate{}, err
		}
	}
	if m.crates == nil {
		m.crates = map[memoryScopedKey]Crate{}
	}
	key := memoryScopedKey{workspace: workspace, id: crate.ID}
	if _, exists := m.crates[key]; exists {
		return Crate{}, fmt.Errorf("crate %s already exists", crate.ID)
	}
	m.crates[key] = cloneCrate(crate)
	m.appendEventLocked(ctx, core.Event{Kind: CrateCreatedEvent, At: crate.CreatedAt, Payload: CrateCreatedPayload(crate)})
	return m.crateWithCountsLocked(crate), nil
}

// UpdateCrate implements CrateStore. Closing a crate holds the same mutex as
// a join and as intake, so no task joins a crate after it closes
// (component-crates invariant 6).
func (m *memory) UpdateCrate(ctx context.Context, id string, patch CratePatch) (Crate, error) {
	if _, err := RequireActor(ctx); err != nil {
		return Crate{}, err
	}
	patch, err := NormalizeCratePatch(patch)
	if err != nil {
		return Crate{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryScopedKey{workspace: workspace, id: strings.TrimSpace(id)}
	current, ok := m.crates[key]
	if !ok {
		return Crate{}, &CrateNotFoundError{ID: id}
	}
	if patch.RequirementIDs != nil {
		if _, err := m.validateTaskContextLocked(workspace, TaskContextInput{RequirementIDs: *patch.RequirementIDs}); err != nil {
			return Crate{}, err
		}
	}
	now := time.Now()
	next, kind, payload := ApplyCratePatch(cloneCrate(current), patch, now)
	if patch.ConsolidationTaskID != nil {
		// The store mutex holds the membership read and the write together
		// (req-crates AC-7.8).
		memberOf := ""
		if task, ok := m.tasks[*patch.ConsolidationTaskID]; ok && task.Workspace == workspace {
			memberOf = task.TaskCrateID()
		}
		if err := CheckCrateConsolidationTask(next, *patch.ConsolidationTaskID, memberOf); err != nil {
			return Crate{}, err
		}
	}
	if next.Branch != nil && !sameOptionalString(current.Branch, next.Branch) {
		// The store mutex holds the member read and the branch write
		// together, so no task from another repository joins in between.
		if err := CheckCrateBranchRepositories(next.ID, next.Branch, m.crateRepositoriesLocked(workspace, next.ID)); err != nil {
			return Crate{}, err
		}
	}
	if kind != "" {
		if next.Branch != nil && !sameOptionalString(current.Branch, next.Branch) {
			var retargets []CrateRetargetedTask
			for _, member := range m.crateMembersLocked(next) {
				adopted, ok := CrateBaseRetarget(member, current.Branch, *next.Branch, patch.RepoBases, false)
				if !ok {
					continue
				}
				previous := member.BaseBranch
				member.BaseBranch = adopted
				m.tasks[member.ID] = member
				retargets = append(retargets, CrateRetargetedTask{TaskID: member.ID, PreviousBaseBranch: previous, BaseBranch: adopted})
			}
			slices.SortFunc(retargets, func(a, b CrateRetargetedTask) int {
				return strings.Compare(a.TaskID, b.TaskID)
			})
			payload = AttachCrateRetargetedTasks(payload, retargets)
		}
		m.crates[key] = cloneCrate(next)
		m.appendEventLocked(ctx, core.Event{Kind: kind, At: CrateTime(now), Payload: payload})
		if kind == CrateClosedEvent {
			// Closing a crate revokes its reply link under the same mutex,
			// after the close event (component-reply-links invariant 4;
			// req-production-feedback AC-9.6).
			actor, _ := RequireActor(ctx)
			m.revokeReplyLinkLocked(ctx, workspace, key.id, actor.ID, CrateTime(now), true)
		}
	}
	return m.crateWithCountsLocked(next), nil
}

// IsCrateBranch implements CrateStore (component-crates invariant 41;
// DEC-155(7)).
func (m *memory) IsCrateBranch(ctx context.Context, branch string) (bool, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.crateBranchLocked(workspace, branch, ""), nil
}

// crateBranchLocked reports whether any open or closed crate of the workspace
// other than exceptID has the branch.
func (m *memory) crateBranchLocked(workspace, branch, exceptID string) bool {
	if branch == "" {
		return false
	}
	for _, crate := range m.crates {
		if crate.Workspace == workspace && crate.ID != exceptID && crate.Branch != nil && *crate.Branch == branch {
			return true
		}
	}
	return false
}

// GetCrate implements CrateStore.
func (m *memory) GetCrate(ctx context.Context, id string) (CrateRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	crate, ok := m.crates[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: strings.TrimSpace(id)}]
	if !ok {
		return CrateRecord{}, &CrateNotFoundError{ID: id}
	}
	members := m.crateMembersLocked(crate)
	record := CrateRecord{Crate: m.crateWithCountsLocked(crate), TaskIDs: make([]string, len(members))}
	for i, member := range members {
		record.TaskIDs[i] = member.ID
	}
	return record, nil
}

// ListCrates implements CrateStore.
func (m *memory) ListCrates(ctx context.Context, query CrateListQuery) ([]Crate, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Crate{}
	for key, crate := range m.crates {
		if key.workspace != workspace || !CrateListMatches(query, crate.State) {
			continue
		}
		out = append(out, m.crateWithCountsLocked(crate))
	}
	SortCrates(out)
	return out, nil
}

// ListCratesWithBriefings implements CrateStore. One pass under the read
// lock lists the crates and looks up each summary by workspace and crate ID.
func (m *memory) ListCratesWithBriefings(ctx context.Context, query CrateListQuery) ([]CrateListRow, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	crates := []Crate{}
	summaries := map[string]CrateBriefingSummary{}
	for key, crate := range m.crates {
		if key.workspace != workspace || !CrateListMatches(query, crate.State) {
			continue
		}
		crates = append(crates, m.crateWithCountsLocked(crate))
		if briefing, ok := m.crateBriefings[memoryScopedKey{workspace: workspace, id: crate.ID}]; ok {
			summaries[crate.ID] = CrateBriefingSummary{Headline: briefing.Headline, GeneratedAt: briefing.GeneratedAt}
		}
	}
	SortCrates(crates)
	return CrateListRows(crates, summaries), nil
}

// ListCrateWithBriefingsPage implements CrateStore. It orders the selected
// crates first and counts the members of the page's crates only.
func (m *memory) ListCrateWithBriefingsPage(ctx context.Context, query CrateListQuery, page PageQuery) ([]CrateListRow, int, error) {
	if err := page.Validate(); err != nil {
		return nil, 0, err
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	selected := []Crate{}
	for key, crate := range m.crates {
		if key.workspace == workspace && CrateListMatches(query, crate.State) {
			selected = append(selected, crate)
		}
	}
	window, total := memoryWindow(page, selected, compareCrates)
	summaries := map[string]CrateBriefingSummary{}
	for i, crate := range window {
		window[i] = m.crateWithCountsLocked(crate)
		if briefing, ok := m.crateBriefings[memoryScopedKey{workspace: workspace, id: crate.ID}]; ok {
			summaries[crate.ID] = CrateBriefingSummary{Headline: briefing.Headline, GeneratedAt: briefing.GeneratedAt}
		}
	}
	return CrateListRows(window, summaries), total, nil
}

// CrateNames implements CrateStore.
func (m *memory) CrateNames(ctx context.Context, ids []string) (map[string]string, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]string, len(ids))
	for _, id := range ids {
		if crate, ok := m.crates[memoryScopedKey{workspace: workspace, id: id}]; ok {
			out[id] = crate.Name
		}
	}
	return out, nil
}

// ListCrateMembers implements CrateStore.
func (m *memory) ListCrateMembers(ctx context.Context, ids []string) (map[string][]CrateMemberTask, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]CrateMemberTask, len(ids))
	for _, id := range ids {
		crate, ok := m.crates[memoryScopedKey{workspace: workspace, id: id}]
		if _, listed := out[id]; !ok || listed {
			continue
		}
		for _, member := range m.crateMembersLocked(crate) {
			out[id] = append(out[id], CrateMemberTask{ID: member.ID, Title: member.Title, State: member.State})
		}
	}
	return out, nil
}

// ListCrateMembersLimited implements CrateStore. It scans the tasks under
// the read lock and keeps at most limit plus one candidates in a max-heap on
// (creation time, ID), so a large crate allocates nothing per member.
func (m *memory) ListCrateMembersLimited(ctx context.Context, crateID, excludeTaskID string, limit int) ([]CrateMemberTask, bool, error) {
	if err := CheckCrateMemberLimit(limit); err != nil {
		return nil, false, err
	}
	// No crate has an empty ID, and a task in no crate has an empty crate
	// ID, so an empty crateID must match nothing, as crate_id='' does in SQL.
	if crateID == "" {
		return []CrateMemberTask{}, false, nil
	}
	workspace := workspaceOrDefault(ctx, "")
	m.mu.RLock()
	defer m.mu.RUnlock()
	kept := &crateMemberHeap{}
	for _, task := range m.tasks {
		if task.Workspace != workspace || task.TaskCrateID() != crateID || task.ID == excludeTaskID {
			continue
		}
		candidate := crateMemberCandidate{createdAt: task.CreatedAt, member: CrateMemberTask{ID: task.ID, Title: task.Title, State: task.State}}
		if kept.Len() <= limit {
			heap.Push(kept, candidate)
		} else if crateMemberBefore(candidate, (*kept)[0]) {
			(*kept)[0] = candidate
			heap.Fix(kept, 0)
		}
	}
	ordered := []crateMemberCandidate(*kept)
	slices.SortFunc(ordered, func(a, b crateMemberCandidate) int {
		if crateMemberBefore(a, b) {
			return -1
		}
		if crateMemberBefore(b, a) {
			return 1
		}
		return 0
	})
	more := len(ordered) > limit
	if more {
		ordered = ordered[:limit]
	}
	members := make([]CrateMemberTask, len(ordered))
	for i, candidate := range ordered {
		members[i] = candidate.member
	}
	return members, more, nil
}

type crateMemberCandidate struct {
	createdAt time.Time
	member    CrateMemberTask
}

func crateMemberBefore(a, b crateMemberCandidate) bool {
	if n := a.createdAt.Compare(b.createdAt); n != 0 {
		return n < 0
	}
	return a.member.ID < b.member.ID
}

// crateMemberHeap is a max-heap: its root is the latest kept candidate, the
// one a earlier candidate replaces.
type crateMemberHeap []crateMemberCandidate

func (h crateMemberHeap) Len() int           { return len(h) }
func (h crateMemberHeap) Less(i, j int) bool { return crateMemberBefore(h[j], h[i]) }
func (h crateMemberHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *crateMemberHeap) Push(x any)        { *h = append(*h, x.(crateMemberCandidate)) }
func (h *crateMemberHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

// ListCrateActivity implements CrateStore: the listed event kinds of the
// crate's current members, newest first (component-crates invariant 13).
func (m *memory) ListCrateActivity(ctx context.Context, id string, query CrateActivityQuery) (CrateActivityPage, error) {
	limit, cursor, err := NormalizeCrateActivityQuery(query)
	if err != nil {
		return CrateActivityPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	crate, ok := m.crates[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: strings.TrimSpace(id)}]
	if !ok {
		return CrateActivityPage{}, &CrateNotFoundError{ID: id}
	}
	var entries []CrateActivityEntry
	for _, member := range m.crateMembersLocked(crate) {
		for _, event := range m.events[member.ID] {
			if !slices.Contains(CrateActivityKinds, event.Kind) || !CrateActivityBefore(event, cursor) {
				continue
			}
			event.Payload = append([]byte(nil), event.Payload...)
			entries = append(entries, CrateActivityEntry{Event: event, TaskTitle: member.Title})
		}
	}
	SortCrateActivity(entries)
	if len(entries) > limit+1 {
		entries = entries[:limit+1]
	}
	return PageCrateActivity(entries, limit), nil
}

// SetTaskCrate implements CrateStore. A join of the crate the task already
// holds changes nothing and records nothing.
func (m *memory) SetTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	crateID, err := NormalizeJoinCrateID(crateID)
	if err != nil {
		return core.Task{}, err
	}
	task, _, err := m.moveTaskCrate(ctx, taskID, crateID, repoBases)
	return task, err
}

// JoinTaskCrate implements CrateStore. changed is decided under the store
// mutex that holds the write.
func (m *memory) JoinTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, false, err
	}
	crateID, err := NormalizeJoinCrateID(crateID)
	if err != nil {
		return core.Task{}, false, err
	}
	return m.moveTaskCrate(ctx, taskID, crateID, repoBases)
}

// ClearTaskCrate implements CrateStore. A task in no crate stays in none and
// records nothing.
func (m *memory) ClearTaskCrate(ctx context.Context, taskID string) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	task, _, err := m.moveTaskCrate(ctx, taskID, "", nil)
	return task, err
}

// moveTaskCrate changes the task's crate and, when invariant 40 applies,
// its base_branch, then appends one task event (component-crates invariants
// 1, 8, and 40; req-crates AC-2.2, AC-2.3, AC-4.1, AC-7.2; DEC-155(7)).
// changed reports whether the task's crate changed.
func (m *memory) moveTaskCrate(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, false, err
	}
	var task core.Task
	changed := false
	// The new crate can narrow the task's decision mode, so the move waits for a
	// merge that relies on the present one.
	err := m.WithTaskSideEffectLock(ctx, DecisionPolicyLockKey, func(ctx context.Context) (err error) {
		task, changed, err = m.moveTaskCrateUnderPolicy(ctx, taskID, crateID, repoBases)
		return err
	})
	return task, changed, err
}

func (m *memory) moveTaskCrateUnderPolicy(ctx context.Context, taskID, crateID string, repoBases map[string]string) (core.Task, bool, error) {
	workspace := workspaceOrDefault(ctx, "")
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok || (workspace != "" && task.Workspace != workspace) {
		return core.Task{}, false, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if crateID != "" {
		if err := m.crateJoinableLocked(task.Workspace, crateID); err != nil {
			return core.Task{}, false, err
		}
	}
	left := task.TaskCrateID()
	changed := left != crateID
	if changed && crateID != "" {
		crate := m.crates[memoryScopedKey{workspace: task.Workspace, id: crateID}]
		if err := CheckCrateJoinRepository(crateID, crate.Branch, m.crateRepositoriesLocked(task.Workspace, crateID), task.Repo); err != nil {
			return core.Task{}, false, err
		}
	}
	if changed {
		payload := TaskCrateMovePayload{TaskID: taskID, CrateID: crateID, LeftCrateID: left}
		if crateID == "" {
			task.Crate = nil
		} else {
			task.Crate = &core.TaskCrate{ID: crateID}
			crate := m.crates[memoryScopedKey{workspace: task.Workspace, id: crateID}]
			if crate.Branch != nil {
				if next, ok := CrateBaseRetarget(task, nil, *crate.Branch, repoBases, true); ok {
					payload.PreviousBaseBranch = task.BaseBranch
					payload.BaseBranch = next
					task.BaseBranch = next
				}
			}
		}
		m.tasks[taskID] = task
		m.appendEventLocked(ctx, TaskCrateMoveEventPayload(payload, CrateTime(time.Now())))
		if err := RequireNarrowedConfirmations(ctx, m.decisionRowsLocked(ctx), taskID); err != nil {
			return core.Task{}, false, err
		}
	}
	if lifecycle, exists := m.github[task.ID]; exists {
		copy := lifecycle
		task.GitHub = &copy
	}
	return m.hydrateTaskLocked(task), changed, nil
}

// crateJoinableLocked refuses a crate that is missing, in another workspace,
// or closed (component-crates invariants 3, 6, and 7).
func (m *memory) crateJoinableLocked(workspace, crateID string) error {
	crate, ok := m.crates[memoryScopedKey{workspace: workspace, id: crateID}]
	if !ok {
		return &CrateNotFoundError{ID: crateID}
	}
	if crate.State != CrateOpen {
		return &CrateClosedError{ID: crateID}
	}
	return nil
}

// crateRepositoriesLocked returns at most CrateRepositoryLimit distinct
// repository names of the crate's tasks in every state, closed and merged
// ones included. It stops at the first second name.
func (m *memory) crateRepositoriesLocked(workspace, crateID string) []string {
	var repos []string
	for _, task := range m.tasks {
		if task.Workspace != workspace || task.TaskCrateID() != crateID || slices.Contains(repos, task.Repo) {
			continue
		}
		repos = append(repos, task.Repo)
		if len(repos) >= CrateRepositoryLimit {
			break
		}
	}
	return repos
}

func (m *memory) crateMembersLocked(crate Crate) []core.Task {
	var members []core.Task
	for _, task := range m.tasks {
		if task.Workspace == crate.Workspace && task.TaskCrateID() == crate.ID {
			members = append(members, task)
		}
	}
	slices.SortFunc(members, func(a, b core.Task) int {
		if n := a.CreatedAt.Compare(b.CreatedAt); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	return members
}

func (m *memory) crateWithCountsLocked(crate Crate) Crate {
	crate = cloneCrate(crate)
	members := m.crateMembersLocked(crate)
	counted := make([]CrateMember, len(members))
	for i, member := range members {
		counted[i] = CrateMember{CrateID: crate.ID, TaskID: member.ID, State: member.State}
	}
	ApplyCrateCounts(&crate, counted)
	return crate
}

func cloneCrate(crate Crate) Crate {
	if crate.TargetDate != nil {
		date := *crate.TargetDate
		crate.TargetDate = &date
	}
	if crate.Branch != nil {
		value := *crate.Branch
		crate.Branch = &value
	}
	if crate.ConsolidationTaskID != nil {
		value := *crate.ConsolidationTaskID
		crate.ConsolidationTaskID = &value
	}
	if crate.ClosedAt != nil {
		closedAt := *crate.ClosedAt
		crate.ClosedAt = &closedAt
	}
	crate.RequirementIDs = append([]string{}, crate.RequirementIDs...)
	return crate
}

// ReadCrateInsightInputs is the memory backend's read under one read lock.
// It gathers the same rows the SQL backends read: the crate, its current
// member tasks, each member's dependencies with the target's ID, title, and
// state, and their events of the listed kinds, each claim with the stage of
// the order it names. It runs no SQL, so invariant 22's statement bound
// applies to the SQL backends only: this read is one locked pass over the
// members, their dependency edges, and their events.
func (m *memory) ReadCrateInsightInputs(ctx context.Context, id string) (CrateInsightInputs, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id = strings.TrimSpace(id)
	crate, ok := m.crates[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: id}]
	if !ok {
		return CrateInsightInputs{}, &CrateNotFoundError{ID: id}
	}
	crate = cloneCrate(crate)
	members := m.crateMembersLocked(crate)
	tasks := make([]core.Task, len(members))
	var rows []CrateInsightEventRow
	var dependencies []CrateInsightDependencyRow
	for i, member := range members {
		// The SQL backends read no body: no part of the insight view or the
		// next-action projection reads it.
		member.Body = ""
		member.Dependencies, member.BlockingTaskIDs, member.Children = nil, nil, nil
		member.Assignee = m.hydrateAssigneeLocked(member.Workspace, member.Assignee)
		if member.Crate != nil {
			crateRef := *member.Crate
			member.Crate = &crateRef
		}
		tasks[i] = member
		// The edge map and the task map are read under the same lock. Only
		// the three target fields are copied, as the SQL backends' join
		// reads them: the task hydrator would also fill blockers and scan
		// children. Dependency writes keep both tasks in one workspace, as
		// the SQL foreign keys do, and a target that is missing or in
		// another workspace is left out as those joins leave it out.
		for dependencyID := range m.dependencies[member.ID] {
			target, ok := m.tasks[dependencyID]
			if !ok || target.Workspace != crate.Workspace {
				continue
			}
			dependencies = append(dependencies, CrateInsightDependencyRow{TaskID: member.ID, Dependency: CrateInsightDependency{ID: target.ID, Title: target.Title, State: target.State}})
		}
		for _, event := range m.events[member.ID] {
			if !slices.Contains(CrateInsightEventKinds, event.Kind) {
				continue
			}
			row := CrateInsightEventRow{TaskID: member.ID, Event: CrateInsightEvent{ID: event.ID, Kind: event.Kind, At: event.At, Payload: append(json.RawMessage(nil), event.Payload...)}}
			if event.Kind == "work_order.claimed" {
				stage, orderID := CrateInsightClaimStage(event.Payload)
				if stage == "" {
					stage = m.workOrders[orderID].Stage
				}
				row.Event.Stage = stage
			}
			rows = append(rows, row)
		}
	}
	return AssembleCrateInsightInputs(crate, tasks, dependencies, rows), nil
}

// GetCrateBriefing implements CrateStore with a copy of the stored row.
func (m *memory) GetCrateBriefing(ctx context.Context, crateID string) (CrateBriefing, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	briefing, ok := m.crateBriefings[memoryScopedKey{workspace: workspaceOrDefault(ctx, ""), id: crateID}]
	if !ok {
		return CrateBriefing{}, fmt.Errorf("%w: crate briefing %s", ErrNotFound, crateID)
	}
	briefing.LookFirst = CloneCrateBriefingEntries(briefing.LookFirst)
	return briefing, nil
}

// RecordCrateBriefing implements CrateStore. It compares and replaces under
// the store mutex, the volatile backend's single serialization point, and
// copies the entries at the boundary (component-crates invariant 29).
func (m *memory) RecordCrateBriefing(ctx context.Context, briefing CrateBriefing) (CrateBriefing, error) {
	if err := ValidateCrateBriefing(briefing); err != nil {
		return CrateBriefing{}, err
	}
	workspace := workspaceOrDefault(ctx, "")
	if workspace == "" {
		return CrateBriefing{}, ErrWorkspaceRequired
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := memoryScopedKey{workspace: workspace, id: briefing.CrateID}
	if stored, ok := m.crateBriefings[key]; ok && stored.Fingerprint == briefing.Fingerprint {
		return CrateBriefing{}, ErrCrateBriefingCurrent
	}
	briefing.WorkspaceID = workspace
	briefing.GeneratedAt = time.Now().UTC().Truncate(time.Microsecond)
	briefing.LookFirst = CloneCrateBriefingEntries(briefing.LookFirst)
	if m.crateBriefings == nil {
		m.crateBriefings = map[memoryScopedKey]CrateBriefing{}
	}
	m.crateBriefings[key] = briefing
	briefing.LookFirst = CloneCrateBriefingEntries(briefing.LookFirst)
	return briefing, nil
}
