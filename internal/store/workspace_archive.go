package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// The workspace events that record an archive and a restore. Each one is
// written in the transaction that changes the workspace row, so the row and
// its history cannot disagree.
const (
	WorkspaceArchivedEvent = "workspace.archived"
	WorkspaceRestoredEvent = "workspace.restored"
)

// The stages of an archive or a restore at which a store calls the identity
// test hook.
const (
	// IdentityHookWorkspaceArchiveLocking runs immediately before the command
	// asks for the workspace lock, with nothing read yet.
	IdentityHookWorkspaceArchiveLocking = "workspace_archive_locking"
	// IdentityHookWorkspaceArchiveLocked runs after the command locked the
	// workspace and before it reads the state or the caller's role.
	IdentityHookWorkspaceArchiveLocked = "workspace_archive_locked"
	// IdentityHookWorkspaceArchiveBeforeCommit runs after the command prepared
	// every write and before any of them becomes visible.
	IdentityHookWorkspaceArchiveBeforeCommit = "workspace_archive_before_commit"
)

type workspaceArchiveClockKey struct{}

// WithWorkspaceArchiveClockForTest fixes the clock of the preview read, so a
// test can place a deadline exactly at the time of the read. No production
// caller sets it.
func WithWorkspaceArchiveClockForTest(ctx context.Context, now time.Time) context.Context {
	return context.WithValue(ctx, workspaceArchiveClockKey{}, now)
}

// WorkspaceArchiveNow is the one clock reading of a preview.
func WorkspaceArchiveNow(ctx context.Context) time.Time {
	if now, ok := ctx.Value(workspaceArchiveClockKey{}).(time.Time); ok {
		return now
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

// ErrWorkspaceNameMismatch refuses an archive whose typed name is not exactly
// the name of the workspace.
var ErrWorkspaceNameMismatch = errors.New("the typed name does not match the workspace name")

// WorkspaceArchiveState is the archive state of one workspace after a command.
// Changed is false when the workspace was already in the requested state, and
// the command then wrote nothing. ArchivedAt and ArchivedBy are set exactly
// while the workspace is archived.
type WorkspaceArchiveState struct {
	ID         string
	Archived   bool
	ArchivedAt time.Time
	ArchivedBy string
	Changed    bool
}

// ArchivedWorkspace is one row of a person's list of archived workspaces.
// ArchivedByName is the display name of the person who archived it, or empty
// when that account has none.
type ArchivedWorkspace struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	ArchivedAt     time.Time `json:"archived_at"`
	ArchivedBy     string    `json:"archived_by"`
	ArchivedByName string    `json:"archived_by_name"`
}

// WorkspaceArchivePreview is what an operator sees before an archive: the
// tasks that are neither merged nor closed, and the orders whose claim is
// still live.
type WorkspaceArchivePreview struct {
	UnfinishedTasks int `json:"unfinished_tasks"`
	LiveClaims      int `json:"live_claims"`
}

// WorkspaceArchiveStore owns the archive state of workspaces. It is separate
// from WorkspaceControlStore, whose reads keep returning every workspace.
type WorkspaceArchiveStore interface {
	// ArchiveWorkspace archives the workspace for the person in ctx, who must
	// hold a role there that manages the workspace. It commits the state, one
	// workspace event, and the change notice together. A workspace that is
	// already archived returns its stored state with Changed false. A missing
	// workspace or right is ErrNotFound, and a name that differs from the
	// stored one is ErrWorkspaceNameMismatch.
	ArchiveWorkspace(ctx context.Context, id, name string) (WorkspaceArchiveState, error)
	// RestoreWorkspace makes an archived workspace live again for a person who
	// holds the operator role there. A live workspace returns Changed false.
	RestoreWorkspace(ctx context.Context, id string) (WorkspaceArchiveState, error)
	// ListArchivedWorkspaces returns the archived workspaces in which the
	// person in ctx holds the operator role, in the order of
	// ListWorkspacesForUser.
	ListArchivedWorkspaces(ctx context.Context) ([]ArchivedWorkspace, error)
	// WorkspaceArchived reads the current state of one workspace. An unknown
	// ID is ErrNotFound, and a caller never treats an error as live.
	WorkspaceArchived(ctx context.Context, id string) (bool, error)
	// WorkspaceArchivePreview counts one live workspace at one time. An
	// archived or missing workspace is ErrNotFound.
	WorkspaceArchivePreview(ctx context.Context, id string) (WorkspaceArchivePreview, error)
	// WorkspaceRunStates reads the run state of the named workspaces in one
	// snapshot, keyed by workspace ID, and of every workspace when none is
	// named. An unknown workspace is left out. A failed read returns no
	// states, so a caller never mistakes a partial answer for a removed
	// workspace.
	WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]WorkspaceRunState, error)
}

// WorkspaceRunState is what a server needs to know to run or stop the
// background work of one workspace. Restores counts the committed restores.
// Change notices can merge, so a server that finds a live workspace with a
// higher count than before has missed a whole archive.
type WorkspaceRunState struct {
	Archived bool
	Restores int64
}

// WorkspaceStateReader is the part of WorkspaceArchiveStore that background
// work reads before it acts.
type WorkspaceStateReader interface {
	WorkspaceArchived(ctx context.Context, id string) (bool, error)
	WorkspaceRunStates(ctx context.Context, ids ...string) (map[string]WorkspaceRunState, error)
}

// WorkspaceRun names the uninterrupted period in which a workspace runs: the
// time since its latest restore. The first step that accepts background work
// reads it once, and the work carries it in its context. An archive therefore
// ends the work, also when a restore follows.
type WorkspaceRun struct {
	ID       string
	Restores int64
	// State is where the work reads later whether its run still lasts.
	State WorkspaceStateReader
}

type workspaceRunKey struct{}

// WithWorkspaceRun makes ctx carry the run. Every GitHub request under ctx then
// checks it right before it goes out, and CheckWorkspaceRun does so for any
// other act. A zero run carries nothing.
func WithWorkspaceRun(ctx context.Context, run WorkspaceRun) context.Context {
	if run.State == nil {
		return ctx
	}
	return github.WithRequestGate(context.WithValue(ctx, workspaceRunKey{}, run), checkWorkspaceRun)
}

// WorkspaceRunFrom returns the run that ctx carries for the workspace.
func WorkspaceRunFrom(ctx context.Context, id string) (WorkspaceRun, bool) {
	run, ok := ctx.Value(workspaceRunKey{}).(WorkspaceRun)
	return run, ok && run.ID == id
}

// AcceptWorkspaceRun reads the run that accepts new work now. open is false for
// an archived workspace.
func AcceptWorkspaceRun(ctx context.Context, reader WorkspaceStateReader, id string) (run WorkspaceRun, open bool, err error) {
	states, err := reader.WorkspaceRunStates(ctx, id)
	if err != nil {
		return WorkspaceRun{}, false, err
	}
	state, ok := states[id]
	if !ok {
		return WorkspaceRun{}, false, WorkspaceArchiveNotFound(id)
	}
	return WorkspaceRun{ID: id, Restores: state.Restores, State: reader}, !state.Archived, nil
}

// WorkspaceOpen reports from the stored state whether the workspace may do
// background work now. Work that carries a run may act only in that run. An
// unreadable state is an error, and no caller takes it as live or as archived.
func WorkspaceOpen(ctx context.Context, reader WorkspaceStateReader, id string) (bool, error) {
	run, carried := WorkspaceRunFrom(ctx, id)
	if !carried {
		archived, err := reader.WorkspaceArchived(ctx, id)
		return err == nil && !archived, err
	}
	current, open, err := AcceptWorkspaceRun(ctx, reader, id)
	return err == nil && open && current.Restores == run.Restores, err
}

type workspaceWorkKey struct{}

// workspaceWork is one piece of background work. refusal is the first refusal
// inside it, and end cancels its context.
type workspaceWork struct {
	refusal atomic.Pointer[github.RequestRefusedError]
	end     context.CancelFunc
}

// RunWorkspaceWork runs one piece of background work whose context carries a
// run. The first refused request or check inside it ends that context, so the
// work starts nothing more and records nothing for the refusal. It then returns
// the refusal, a *github.RequestRefusedError, and otherwise the work's error.
func RunWorkspaceWork(ctx context.Context, work func(context.Context) error) error {
	scoped, end := context.WithCancel(ctx)
	defer end()
	piece := &workspaceWork{end: end}
	err := work(context.WithValue(scoped, workspaceWorkKey{}, piece))
	if refusal := piece.refusal.Load(); refusal != nil {
		return refusal
	}
	return err
}

// WorkspaceWorkRefusal returns the refusal that ended the piece of work of ctx,
// or nil. It also answers under a context that outlives the work's end.
func WorkspaceWorkRefusal(ctx context.Context) error {
	if piece, ok := ctx.Value(workspaceWorkKey{}).(*workspaceWork); ok {
		if refusal := piece.refusal.Load(); refusal != nil {
			return refusal
		}
	}
	return nil
}

// WorkspaceWorkOver reports whether err says that the workspace of the work was
// archived. Nothing tries such work again.
func WorkspaceWorkOver(err error) bool {
	refused := github.RequestRefused(err)
	return refused != nil && !refused.Unread
}

// CheckWorkspaceRun returns a refusal when the run that ctx carries has ended,
// or when that cannot be read. Without a carried run it reads nothing and
// allows the act.
func CheckWorkspaceRun(ctx context.Context) error { return github.CheckRequestGate(ctx) }

func checkWorkspaceRun(ctx context.Context) error {
	if err := WorkspaceWorkRefusal(ctx); err != nil {
		return err
	}
	run := ctx.Value(workspaceRunKey{}).(WorkspaceRun)
	open, err := WorkspaceOpen(ctx, run.State, run.ID)
	if open {
		return nil
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	refusal := &github.RequestRefusedError{Unread: err != nil}
	if piece, ok := ctx.Value(workspaceWorkKey{}).(*workspaceWork); ok {
		piece.refusal.CompareAndSwap(nil, refusal)
		piece.end()
	}
	return refusal
}

// ArchivedWorkspaceOf names the first archived workspace among ids, or nothing
// when all of them are live. One read answers for all, so an archive cannot
// slip between two of them.
func ArchivedWorkspaceOf(ctx context.Context, reader WorkspaceStateReader, ids ...string) (string, error) {
	states, err := reader.WorkspaceRunStates(ctx, ids...)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		state, ok := states[id]
		if !ok {
			return "", WorkspaceArchiveNotFound(id)
		}
		if state.Archived {
			return id, nil
		}
	}
	return "", nil
}

// ErrWorkspaceSettingsNotLoaded refuses a restore because this server cannot
// run the workspace with its stored settings.
var ErrWorkspaceSettingsNotLoaded = errors.New("the workspace settings do not load on this server")

type workspaceRestoreCheckKey struct{}

// WithWorkspaceRestoreCheck makes a restore under ctx test the stored settings
// document before it writes anything. The command calls check while it holds
// the workspace lock, so check must not read or write the store.
func WithWorkspaceRestoreCheck(ctx context.Context, check func(id string, configYAML []byte) error) context.Context {
	return context.WithValue(ctx, workspaceRestoreCheckKey{}, check)
}

// CheckWorkspaceRestore runs the check of ctx, if it has one, on the settings
// that the caller read under the workspace lock.
func CheckWorkspaceRestore(ctx context.Context, id string, configYAML []byte) error {
	check, _ := ctx.Value(workspaceRestoreCheckKey{}).(func(string, []byte) error)
	if check == nil {
		return nil
	}
	if err := check(id, configYAML); err != nil {
		return fmt.Errorf("%w: %w", ErrWorkspaceSettingsNotLoaded, err)
	}
	return nil
}

// WorkspaceArchiveActor returns the ID of the person who acts in ctx. An
// archive command records that person, so the actor and the owner of the
// verified credential must be the same person.
func WorkspaceArchiveActor(ctx context.Context) (string, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return "", err
	}
	credential, ok := CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser {
		return "", errors.New("authenticated user credential is required")
	}
	if actor.Role != core.ActorUser || actor.ID != UserActorID(credential.OwnerUserID) {
		return "", errors.New("the actor must be the owner of the credential")
	}
	return credential.OwnerUserID, nil
}

// WorkspaceArchiveNotFound is the one refusal for a missing workspace and for
// a person without the needed right there.
func WorkspaceArchiveNotFound(id string) error {
	return fmt.Errorf("%w: workspace %s", ErrNotFound, id)
}

// WorkspaceArchivedPayload is the payload of workspace.archived.
func WorkspaceArchivedPayload(id, name, userID string, at time.Time) map[string]any {
	return map[string]any{"workspace_id": id, "name": name, "archived_by": userID, "archived_at": at}
}

// WorkspaceRestoredPayload is the payload of workspace.restored.
func WorkspaceRestoredPayload(id, name, userID string) map[string]any {
	return map[string]any{"workspace_id": id, "name": name, "restored_by": userID}
}

// LiveClaimSQL is the condition under which a stored order holds a live claim
// at the bound time, as ProjectWorkOrderAt decides it: the order is claimed,
// and neither its execution deadline nor its lease has passed. A deadline
// equal to the time has passed. now is the placeholder of the bound time.
func LiveClaimSQL(now string) string {
	return "state='claimed' AND (execution_deadline IS NULL OR execution_deadline > " + now + ")" +
		" AND (lease_expires_at IS NULL OR lease_expires_at > " + now + ")"
}

// archivedLocked reports whether the workspace is archived. A role map entry
// without a workspace row belongs to no archived workspace. The caller holds
// m.mu for reading or writing.
func (m *volatileMemory) archivedLocked(workspaceID string) bool {
	return m.workspaces[workspaceID].Archived
}

// archivedOperatorRowsLocked is the only read that lets a role in an archived
// workspace count, and only the list and the restore call it. It returns the
// archived workspaces in which the active person holds the operator role, or
// only the one named by id.
func (m *volatileMemory) archivedOperatorRowsLocked(userID, id string) []ArchivedWorkspace {
	if !m.userActive(userID) {
		return nil
	}
	var records []core.Workspace
	for key, binding := range m.memberships {
		record := m.workspaces[key.workspace]
		if key.id != userID || binding.Role != core.WorkspaceRoleOperator || !record.Archived || id != "" && record.ID != id {
			continue
		}
		records = append(records, record.Workspace)
	}
	sortWorkspaces(records)
	var rows []ArchivedWorkspace
	for _, workspace := range records {
		record := m.workspaces[workspace.ID]
		rows = append(rows, ArchivedWorkspace{
			ID: record.ID, Name: record.Name, ArchivedAt: *record.ArchivedAt, ArchivedBy: record.ArchivedBy,
			ArchivedByName: m.users[record.ArchivedBy].DisplayName,
		})
	}
	return rows
}

func (r workspaceRecord) archiveState(changed bool) WorkspaceArchiveState {
	state := WorkspaceArchiveState{ID: r.ID, Archived: r.Archived, ArchivedBy: r.ArchivedBy, Changed: changed}
	if r.ArchivedAt != nil {
		state.ArchivedAt = *r.ArchivedAt
	}
	return state
}

// ArchiveWorkspace implements WorkspaceArchiveStore. One hold of the mutex
// covers the state read, the role check, the row, the event, the notice, and
// the rebuild of the derived membership maps.
func (m *volatileMemory) ArchiveWorkspace(ctx context.Context, id, name string) (WorkspaceArchiveState, error) {
	if _, err := RequireActor(ctx); err != nil {
		return WorkspaceArchiveState{}, err
	}
	userID, err := WorkspaceArchiveActor(ctx)
	if err != nil {
		return WorkspaceArchiveState{}, err
	}
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveLocking); err != nil {
		return WorkspaceArchiveState{}, err
	}
	m.lock()
	defer m.unlock()
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveLocked); err != nil {
		return WorkspaceArchiveState{}, err
	}
	record, ok := m.workspaces[id]
	binding, bound := m.memberships[memoryScopedKey{workspace: id, id: userID}]
	if !ok || !bound || !m.userActive(userID) || !core.RoleAllows(binding.Role, core.CapabilityManageWorkspace) {
		return WorkspaceArchiveState{}, WorkspaceArchiveNotFound(id)
	}
	if record.Archived {
		return record.archiveState(false), nil
	}
	if record.Name != name {
		return WorkspaceArchiveState{}, ErrWorkspaceNameMismatch
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	record.Archived, record.ArchivedAt, record.ArchivedBy = true, &at, userID
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveBeforeCommit); err != nil {
		return WorkspaceArchiveState{}, err
	}
	m.workspaces[id] = record
	m.workspaceEventLocked(ctx, id, core.Event{Kind: WorkspaceArchivedEvent, At: at, Payload: core.JSONPayload(WorkspaceArchivedPayload(id, record.Name, userID, at))})
	return record.archiveState(true), nil
}

// RestoreWorkspace implements WorkspaceArchiveStore.
func (m *volatileMemory) RestoreWorkspace(ctx context.Context, id string) (WorkspaceArchiveState, error) {
	if _, err := RequireActor(ctx); err != nil {
		return WorkspaceArchiveState{}, err
	}
	userID, err := WorkspaceArchiveActor(ctx)
	if err != nil {
		return WorkspaceArchiveState{}, err
	}
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveLocking); err != nil {
		return WorkspaceArchiveState{}, err
	}
	m.lock()
	defer m.unlock()
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveLocked); err != nil {
		return WorkspaceArchiveState{}, err
	}
	record, ok := m.workspaces[id]
	if !ok {
		return WorkspaceArchiveState{}, WorkspaceArchiveNotFound(id)
	}
	if !record.Archived {
		binding, bound := m.memberships[memoryScopedKey{workspace: id, id: userID}]
		if !bound || !m.userActive(userID) || binding.Role != core.WorkspaceRoleOperator {
			return WorkspaceArchiveState{}, WorkspaceArchiveNotFound(id)
		}
		return record.archiveState(false), nil
	}
	if len(m.archivedOperatorRowsLocked(userID, id)) == 0 {
		return WorkspaceArchiveState{}, WorkspaceArchiveNotFound(id)
	}
	if err := CheckWorkspaceRestore(ctx, id, []byte(record.ConfigYAML)); err != nil {
		return WorkspaceArchiveState{}, err
	}
	record.Archived, record.ArchivedAt, record.ArchivedBy = false, nil, ""
	if err := RunIdentityTestHook(ctx, IdentityHookWorkspaceArchiveBeforeCommit); err != nil {
		return WorkspaceArchiveState{}, err
	}
	m.workspaces[id] = record
	m.workspaceEventLocked(ctx, id, core.Event{Kind: WorkspaceRestoredEvent, Payload: core.JSONPayload(WorkspaceRestoredPayload(id, record.Name, userID))})
	return record.archiveState(true), nil
}

// ListArchivedWorkspaces implements WorkspaceArchiveStore.
func (m *volatileMemory) ListArchivedWorkspaces(ctx context.Context) ([]ArchivedWorkspace, error) {
	userID, err := WorkspaceArchiveActor(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.archivedOperatorRowsLocked(userID, ""), nil
}

// WorkspaceArchived implements WorkspaceArchiveStore.
func (m *volatileMemory) WorkspaceArchived(_ context.Context, id string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, ok := m.workspaces[id]
	if !ok {
		return false, WorkspaceArchiveNotFound(id)
	}
	return record.Archived, nil
}

// WorkspaceRunStates implements WorkspaceArchiveStore.
func (m *volatileMemory) WorkspaceRunStates(_ context.Context, ids ...string) (map[string]WorkspaceRunState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Events without a task share one list for every workspace, so the payload
	// says which workspace a restore belongs to.
	restores := map[string]int64{}
	for _, event := range m.events[""] {
		if event.Kind != WorkspaceRestoredEvent {
			continue
		}
		var restored struct {
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.Unmarshal(event.Payload, &restored); err != nil {
			return nil, fmt.Errorf("read a restore event: %w", err)
		}
		restores[restored.WorkspaceID]++
	}
	states := make(map[string]WorkspaceRunState, len(m.workspaces))
	for id, record := range m.workspaces {
		if len(ids) == 0 || slices.Contains(ids, id) {
			states[id] = WorkspaceRunState{Archived: record.Archived, Restores: restores[id]}
		}
	}
	return states, nil
}

// WorkspaceArchivePreview implements WorkspaceArchiveStore. Both counts come
// from one hold of the mutex and one clock reading.
func (m *volatileMemory) WorkspaceArchivePreview(ctx context.Context, id string) (WorkspaceArchivePreview, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if record, ok := m.workspaces[id]; !ok || record.Archived {
		return WorkspaceArchivePreview{}, WorkspaceArchiveNotFound(id)
	}
	now := WorkspaceArchiveNow(ctx)
	var preview WorkspaceArchivePreview
	for _, task := range m.tasks {
		if task.Workspace == id && !core.TaskTerminal(task.State) {
			preview.UnfinishedTasks++
		}
	}
	for _, order := range m.workOrders {
		if m.tasks[order.TaskID].Workspace == id && ProjectWorkOrderAt(order, now).State == core.WorkOrderClaimed {
			preview.LiveClaims++
		}
	}
	return preview, nil
}
