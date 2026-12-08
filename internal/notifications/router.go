package notifications

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// PersonActor returns the person ID of a recorded actor, and empty for any
// actor that is not a person: a system actor, a worker, a runner, an agent
// credential, a link, or a provider identity (component-operator-
// notifications invariants 5 and 14). A person's recorded actor is
// "user:<id>" with the human role (store.UserActorID).
func PersonActor(actorID string, role core.ActorRole) string {
	if role != core.ActorHuman {
		return ""
	}
	id, ok := strings.CutPrefix(strings.TrimSpace(actorID), "user:")
	if !ok || id == "" || strings.ContainsAny(id, ": \t\r\n") {
		return ""
	}
	return id
}

// taskScoped reports whether a category follows the task scope filter
// (invariant 6; AC-3.2).
func taskScoped(category string) bool {
	return category == CategoryApprovals || category == CategoryFailures || category == CategoryCompletions
}

// actionRequired reports whether digest pruning checks the entry's subject
// (invariant 9; AC-2.3). Completions report a finished act and always stay.
func actionRequired(category string) bool {
	return category != CategoryCompletions
}

func knownCategory(category string) bool {
	for _, known := range Categories {
		if category == known {
			return true
		}
	}
	return false
}

// route returns the recipient's effective mode for the event and the
// person's preferences, or false when the person must not receive it
// (component-operator-notifications invariants 4 to 7;
// req-operator-notifications AC-3.1, AC-3.2, AC-3.3). The member list comes
// from the requester-free recipients read (invariant 14), so the role is the
// person's current role in the event's workspace.
func (s *Service) route(ctx context.Context, e Event, recipient store.NotificationRecipient) (string, store.NotificationPreferences, bool) {
	if recipient.UserID == "" || recipient.Email == "" {
		return "", store.NotificationPreferences{}, false
	}
	if !core.RoleAllows(recipient.Role, core.CapabilityViewWorkspace) {
		return "", store.NotificationPreferences{}, false
	}
	// Self-action suppression (invariant 5; AC-3.1).
	if e.ActorUserID != "" && e.ActorUserID == recipient.UserID {
		return "", store.NotificationPreferences{}, false
	}
	prefs, err := s.Store.GetNotificationPreferences(ctx, recipient.UserID)
	if err != nil {
		s.logf("notification not routed for one recipient: the preference read failed. workspace=%s category=%s error=%q", e.WorkspaceID, e.Category, logText(err))
		return "", store.NotificationPreferences{}, false
	}
	// Task scope applies to task categories only (invariant 6; AC-3.2).
	if taskScoped(e.Category) && EffectiveTaskScope(prefs, e.WorkspaceID) == ScopeAssignedToMe && e.TaskAssignee != recipient.UserID {
		return "", store.NotificationPreferences{}, false
	}
	modes := EffectiveCategories(prefs,
		core.RoleAllows(recipient.Role, core.CapabilityOperateGates),
		core.RoleAllows(recipient.Role, core.CapabilityConfirmDocuments))
	return modes[e.Category], prefs, true
}

// Task reasons of the category mapping (component-operator-notifications,
// Category mapping). Every other name is a next-action reason of
// component-next-action; parked and merged are task states.
const (
	ReasonParked = "parked"
	ReasonMerged = "merged"
)

// TaskReasonCategory returns the category of a task's primary next-action
// reason, or false for a reason in no category, review_recovery included.
// dispatch_exhausted reads as parked, because a parked task notifies
// whichever of the two its next action reads.
func TaskReasonCategory(kind string) (reason, category string, ok bool) {
	switch kind {
	case "plan_approval", "plan_revision", "merge_approval", "merge_execution", "agent_question", "verification_disposition":
		return kind, CategoryApprovals, true
	case "job_failure", "review_bounce_limit", "check_hold", "merge_conflict", "forge_failure", "stalled", "dependency_unsatisfiable":
		return kind, CategoryFailures, true
	case "parked", "dispatch_exhausted":
		return ReasonParked, CategoryFailures, true
	}
	return "", "", false
}

// reasonSummary is the plain-English line of a task email.
func reasonSummary(reason string) string {
	switch reason {
	case "plan_approval":
		return "A plan waits for your approval."
	case "plan_revision":
		return "An agent asks for a change to the approved plan."
	case "merge_approval":
		return "A reviewed change waits for your merge approval."
	case "merge_execution":
		return "An approved change waits for you to merge it."
	case "agent_question":
		return "An agent stopped and asks a question."
	case "verification_disposition":
		return "A verification result waits for your decision."
	case "job_failure":
		return "A job failed, and the task waits for you."
	case "review_bounce_limit":
		return "The task used all of its review rounds."
	case "check_hold":
		return "A failed or stuck check stops the merge."
	case "merge_conflict":
		return "The automatic fix for a merge conflict stopped."
	case "forge_failure":
		return "A GitHub step for the task failed."
	case "stalled":
		return "Work on the task stopped, and the task waits for you."
	case ReasonParked:
		return "The task is parked."
	case "dependency_unsatisfiable":
		return "A task that this task depends on can not merge."
	case ReasonMerged:
		return "The task merged."
	}
	return "The task needs your attention."
}

// TaskState is what a task watch reads before and after a write: the task's
// workspace, title, state, assignee, and primary next-action reason, and the
// order the next action names.
type TaskState struct {
	Workspace string
	Title     string
	State     core.TaskState
	Assignee  string
	Reason    string
	OrderID   string
}

// TaskStateReader reads one task's TaskState at now. The daemon wires it to
// the store's task and next-action reads. A watch passes the same now to its
// read before the write and its read after it, so a deadline that passes in
// between never reads as an occurrence the write opened (approved plan,
// item 4: the same clock for the comparison).
type TaskStateReader func(ctx context.Context, taskID string, now time.Time) (TaskState, error)

type watchedTasksKey struct{}

type openedByKey struct{}

type heldKey struct{}

// heldNotifications are the events of watched writes made while the caller
// holds a task side-effect lock.
type heldNotifications struct {
	mu     sync.Mutex
	events []Event
}

// HoldUntilUnlocked returns a context for the callback of a task side-effect
// lock and the function to run once the lock is released. A watch under that
// context reads the task right after its write, as always, but routes the
// events it found only when release runs, so routing reads and queue
// appends happen outside the lock (approved plan, item 4: the hook runs
// outside the existing transaction and side-effect lock). A held context
// inside another held context adds to the outer one.
func (s *Service) HoldUntilUnlocked(ctx context.Context) (context.Context, func()) {
	if !s.enabled() {
		return ctx, func() {}
	}
	if _, ok := ctx.Value(heldKey{}).(*heldNotifications); ok {
		return ctx, func() {}
	}
	held := &heldNotifications{}
	ctx = context.WithValue(ctx, heldKey{}, held)
	return ctx, func() {
		held.mu.Lock()
		events := held.events
		held.events = nil
		held.mu.Unlock()
		for _, event := range events {
			s.Notify(context.WithoutCancel(ctx), event)
		}
	}
}

// notifyOrHold routes an event now, or holds it until the enclosing side
// effect lock is released.
func (s *Service) notifyOrHold(ctx context.Context, event Event) {
	if held, ok := ctx.Value(heldKey{}).(*heldNotifications); ok {
		held.mu.Lock()
		held.events = append(held.events, event)
		held.mu.Unlock()
		return
	}
	s.Notify(ctx, event)
}

// WithOpenedBy names the committed record a watched write changes when that
// write appends no task event, such as a publication row that turns failed.
// The watch uses it as the occurrence identifier only when the write's
// collector holds no event of the task.
func WithOpenedBy(ctx context.Context, opened string) context.Context {
	return context.WithValue(ctx, openedByKey{}, opened)
}

// WatchTasks is the task hook seam (invariants 13 and 14). It reads each
// task's primary next action before the caller's write and returns a context
// for the write and a function the caller runs when the write returns. On
// success that function reads the tasks again and notifies each task whose
// write opened a new primary reason in a category, or merged it. The key of
// the occurrence holds the ID of the newest task event that write appended,
// read from the write's own collector (store.WithOccurrenceCollector). A
// write that leaves the same reason open, fails, or rolls back notifies
// nobody. A watch inside another watch of the same task does nothing, so one
// write notifies once.
//
// The same function also notifies the dependents that the write marked
// unsatisfiable: the collector holds their task.dependency_unsatisfiable
// events.
//
// With mail disabled, or no reader, it reads nothing (invariant 11).
func (s *Service) WatchTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	return s.watch(ctx, true, taskIDs)
}

// WatchNewTasks is WatchTasks for a write that creates the tasks: it reads
// nothing before the write, and a reason the new task opens counts as new.
func (s *Service) WatchNewTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	return s.watch(ctx, false, taskIDs)
}

func (s *Service) watch(ctx context.Context, readBefore bool, taskIDs []string) (context.Context, func(error)) {
	noop := func(error) {}
	if !s.enabled() || s.Tasks == nil {
		return ctx, noop
	}
	outer, _ := ctx.Value(watchedTasksKey{}).(map[string]bool)
	clock := s.now()
	before := map[string]TaskState{}
	watched := map[string]bool{}
	for id := range outer {
		watched[id] = true
	}
	var ids []string
	for _, id := range taskIDs {
		if id == "" || watched[id] {
			continue
		}
		watched[id] = true
		var state TaskState
		if readBefore {
			var err error
			state, err = s.Tasks(ctx, id, clock)
			if err != nil {
				// Without the state before the write, a reason cannot be
				// called new, so this task notifies nobody.
				continue
			}
		}
		before[id] = state
		ids = append(ids, id)
	}
	ctx = context.WithValue(ctx, watchedTasksKey{}, watched)
	ctx, collector := store.WithOccurrenceCollector(ctx)
	return ctx, func(err error) {
		if err != nil {
			return
		}
		defer func() {
			if recover() != nil {
				s.logf("notification not routed: the task hook stopped on an internal fault")
			}
		}()
		for _, id := range ids {
			s.afterTaskWrite(ctx, id, before[id], collector, clock)
		}
		if len(outer) == 0 {
			s.afterDependencyOutcome(ctx, watched, collector, clock)
		}
	}
}

func (s *Service) afterTaskWrite(ctx context.Context, taskID string, before TaskState, collector *store.OccurrenceCollector, clock time.Time) {
	after, err := s.Tasks(ctx, taskID, clock)
	if err != nil {
		s.logf("notification not routed: the task read after the write failed. workspace=%s error=%q", before.Workspace, logText(err))
		return
	}
	opened, hasEvent := collector.Latest(taskID)
	actor := ""
	if hasEvent {
		actor = PersonActor(opened.ActorID, opened.Role)
	}
	openedID := ""
	if hasEvent {
		openedID = "event-" + strconv.FormatInt(opened.ID, 10)
	} else if opened, _ := ctx.Value(openedByKey{}).(string); opened != "" {
		openedID = opened
	} else if after.OrderID != "" {
		// A write with no task event, such as a recorded claim failure,
		// names the order it changed.
		openedID = "order-" + after.OrderID
	}
	if openedID == "" {
		return
	}
	if after.State == core.TaskMerged && before.State != core.TaskMerged {
		s.notifyOrHold(ctx, s.taskEvent(taskID, after, ReasonMerged, CategoryCompletions, openedID, actor))
		return
	}
	reason, category, ok := TaskReasonCategory(after.Reason)
	if !ok {
		return
	}
	if previous, _, wasOK := TaskReasonCategory(before.Reason); wasOK && previous == reason {
		return
	}
	s.notifyOrHold(ctx, s.taskEvent(taskID, after, reason, category, openedID, actor))
}

func (s *Service) afterDependencyOutcome(ctx context.Context, watched map[string]bool, collector *store.OccurrenceCollector, clock time.Time) {
	seen := map[string]bool{}
	for _, event := range collector.Events() {
		if event.Kind != "task.dependency_unsatisfiable" || seen[event.TaskID] || watched[event.TaskID] {
			continue
		}
		seen[event.TaskID] = true
		after, err := s.Tasks(ctx, event.TaskID, clock)
		if err != nil {
			s.logf("notification not routed: the dependent task read failed. error=%q", logText(err))
			continue
		}
		if after.Reason != "dependency_unsatisfiable" {
			continue
		}
		latest, _ := collector.Latest(event.TaskID)
		s.notifyOrHold(ctx, s.taskEvent(event.TaskID, after, after.Reason, CategoryFailures, "event-"+strconv.FormatInt(latest.ID, 10), PersonActor(latest.ActorID, latest.Role)))
	}
}

func (s *Service) taskEvent(taskID string, state TaskState, reason, category, openedID, actor string) Event {
	return Event{
		WorkspaceID:  state.Workspace,
		Key:          TaskEventKey(taskID, reason, openedID),
		ActorUserID:  actor,
		Category:     category,
		SubjectType:  SubjectTask,
		SubjectID:    taskID,
		TaskAssignee: state.Assignee,
		Title:        state.Title,
		Summary:      reasonSummary(reason),
		TargetPath:   TaskPath(state.Workspace, taskID),
	}
}

// StoreTaskStates reads a task and its primary next action from the store
// at now (component-next-action), for WatchTasks and digest pruning.
func StoreTaskStates(st store.Store) TaskStateReader {
	return func(ctx context.Context, taskID string, now time.Time) (TaskState, error) {
		task, err := st.GetTask(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		ctx = store.WithWorkspace(ctx, task.Workspace)
		action, err := store.ReadNextAction(ctx, st, taskID, store.NextActionOptions{Now: now.UTC(), CompactOnly: true})
		if err != nil {
			return TaskState{}, err
		}
		state := TaskState{Workspace: task.Workspace, Title: task.Title, State: task.State, Reason: action.Kind}
		if task.Assignee != nil {
			state.Assignee = task.Assignee.UserID
		}
		if action.CurrentOrder != nil {
			state.OrderID = action.CurrentOrder.ID
		}
		return state, nil
	}
}

// StoreTaskReason reads a task's primary reason for digest pruning at now,
// with dispatch_exhausted read as parked.
func StoreTaskReason(read TaskStateReader, now func() time.Time) TaskReason {
	return func(ctx context.Context, taskID string) (string, error) {
		state, err := read(ctx, taskID, now())
		if err != nil {
			return "", err
		}
		if reason, _, ok := TaskReasonCategory(state.Reason); ok {
			return reason, nil
		}
		return state.Reason, nil
	}
}
