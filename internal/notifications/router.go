package notifications

import (
	"context"
	"encoding/json"
	"slices"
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
func (s *Router) route(ctx context.Context, e Event, recipient store.NotificationRecipient) (string, store.NotificationPreferences, bool) {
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

// TaskState is what a task hook and digest pruning read about one task: its
// workspace, title, state, assignee, primary next-action reason, the order
// the next action names with its stall reason, and the identity of the live
// occurrence of that reason (Occurrence; see LiveOccurrence). A merged task
// carries the identity of its merge.
type TaskState struct {
	Workspace   string
	Title       string
	State       core.TaskState
	Assignee    string
	Reason      string
	OrderID     string
	StallReason string
	Occurrence  string
}

// TaskStateReader reads one task's TaskState at now. The daemon wires it to
// the store's task, next-action, event, and claim-failure reads.
type TaskStateReader func(ctx context.Context, taskID string, now time.Time) (TaskState, error)

// Occurrence identities (component-operator-notifications invariants 8, 9,
// and 13; approved plan, "Committed identifiers for notification
// occurrences"). An occurrence of a task reason is identified by the
// committed task event that opened it, "event-<id>". A claim-failure stall,
// which no task event records, is identified by its persisted claim-failure
// record: the order and the time of the first failure of the run,
// "claim-failure-<order>-<unix microseconds>".

// eventOccurrence is the identity of an occurrence that a task event opened.
func eventOccurrence(id int64) string { return "event-" + strconv.FormatInt(id, 10) }

// eventOccurrenceID reads the event ID back from an event identity.
func eventOccurrenceID(occurrence string) (int64, bool) {
	raw, ok := strings.CutPrefix(occurrence, "event-")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

// ClaimFailureOccurrence is the identity of the claim-failure stall a
// persisted claim-failure record names.
func ClaimFailureOccurrence(record core.WorkOrderClaimFailure) string {
	if record.WorkOrderID == "" || record.FirstFailedAt.IsZero() {
		return ""
	}
	return "claim-failure-" + record.WorkOrderID + "-" + strconv.FormatInt(record.FirstFailedAt.UTC().UnixMicro(), 10)
}

// occurrenceRule says which committed task events open an occurrence of one
// reason. With resets nil each opening event starts a new occurrence that
// replaces the one before, as a new transition into a gate does. With resets
// set, the occurrence is the run of the reason from its first opening event
// to the next reset event, and a later opening event in the same run, such
// as a second dependency marker or a changed check hold, leaves the same
// occurrence open (invariant 13: "A later write that leaves the same
// occurrence open notifies nobody").
type occurrenceRule struct {
	opens  func(e core.Event, orderID string) bool
	resets func(e core.Event, orderID string) bool
}

type stateChange struct {
	To      string `json:"to"`
	Command string `json:"command"`
}

func readStateChange(e core.Event) (stateChange, bool) {
	if e.Kind != "task.state_changed" {
		return stateChange{}, false
	}
	var change stateChange
	if json.Unmarshal(e.Payload, &change) != nil {
		return stateChange{}, false
	}
	return change, true
}

func transitionBy(command core.TaskCommand) func(core.Event, string) bool {
	return func(e core.Event, _ string) bool {
		change, ok := readStateChange(e)
		return ok && change.Command == string(command)
	}
}

func transitionTo(state core.TaskState) func(core.Event, string) bool {
	return func(e core.Event, _ string) bool {
		change, ok := readStateChange(e)
		return ok && change.To == string(state)
	}
}

func kindIn(kinds ...string) func(core.Event, string) bool {
	return func(e core.Event, _ string) bool { return slices.Contains(kinds, e.Kind) }
}

func anyStateChange(e core.Event, _ string) bool { return e.Kind == "task.state_changed" }

// orderEvent reports whether an order event belongs to the order the next
// action names. Order events carry the order's job ID.
func orderEvent(e core.Event, orderID string, kinds ...string) bool {
	return slices.Contains(kinds, e.Kind) && (orderID == "" || e.JobID == orderID)
}

var stallOpeningKinds = []string{
	"work_order.timed_out", "work_order.expired", "work_order.released", "work_order.recovered",
	"work_order.recovery_exhausted", "work_order.child_failed", "work_order.created",
	"work_order.redispatched", "work_order.requeued",
}

// occurrenceRules maps each task reason of the category mapping to its
// opening events (approved plan, item 4, hook map and identifier table).
var occurrenceRules = map[string]occurrenceRule{
	"plan_approval":       {opens: transitionBy(core.TaskGateSpec)},
	"plan_revision":       {opens: transitionBy(core.TaskGatePlanRevision)},
	"merge_approval":      {opens: transitionBy(core.TaskGateMerge)},
	"review_bounce_limit": {opens: transitionBy(core.TaskStageBounceLimit)},
	"job_failure":         {opens: transitionBy(core.TaskJobFail)},
	"merge_execution":     {opens: transitionTo(core.TaskApproved)},
	ReasonParked:          {opens: transitionTo(core.TaskParked)},
	ReasonMerged:          {opens: transitionTo(core.TaskMerged)},
	"agent_question": {opens: func(e core.Event, orderID string) bool {
		return orderEvent(e, orderID, "work_order.released")
	}},
	"verification_disposition": {opens: func(e core.Event, orderID string) bool {
		return orderEvent(e, orderID, "work_order.released")
	}},
	"check_hold": {
		opens:  kindIn("merge.check_hold"),
		resets: func(e core.Event, o string) bool { return e.Kind == "merge.check_hold_cleared" || anyStateChange(e, o) },
	},
	"merge_conflict": {
		opens:  kindIn("merge.conflict_dispatch_exhausted"),
		resets: func(e core.Event, o string) bool { return e.Kind == "merge.conflict_cleared" || anyStateChange(e, o) },
	},
	"forge_failure": {
		opens: kindIn("merge.failed", "review.publication_failed", "github_issue.publication_failed"),
		resets: func(e core.Event, o string) bool {
			return anyStateChange(e, o) || slices.Contains([]string{"merge.confirmed", "review.publication_published", "github_issue.publication_published"}, e.Kind)
		},
	},
	"dependency_unsatisfiable": {
		opens:  kindIn("task.dependency_unsatisfiable"),
		resets: func(e core.Event, o string) bool { return e.Kind == "task.dependency_removed" || anyStateChange(e, o) },
	},
	"stalled": {
		opens: func(e core.Event, orderID string) bool {
			return orderEvent(e, orderID, stallOpeningKinds...) || e.Kind == "task.assignee.set" || e.Kind == "task.assignee.cleared"
		},
		resets: func(e core.Event, orderID string) bool {
			return orderEvent(e, orderID, "work_order.claimed") || anyStateChange(e, orderID)
		},
	},
}

// LiveOccurrence returns the identity of the live occurrence of reason from
// a task's committed events: the newest opening event for a reason whose
// openings replace each other, or the first opening event since the last
// reset for a reason that stays open across later openings. It returns
// empty when no committed event opened the reason.
func LiveOccurrence(reason, orderID string, events []core.Event) string {
	rule, ok := occurrenceRules[reason]
	if !ok {
		return ""
	}
	sorted := slices.Clone(events)
	slices.SortFunc(sorted, func(a, b core.Event) int { return cmpInt64(a.ID, b.ID) })
	live := ""
	for _, event := range sorted {
		if rule.resets != nil && rule.resets(event, orderID) {
			live = ""
			continue
		}
		if !rule.opens(event, orderID) {
			continue
		}
		if rule.resets == nil || live == "" {
			live = eventOccurrence(event.ID)
		}
	}
	return live
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

type watchedTasksKey struct{}

type openingsKey struct{}

// openings holds occurrence identities that a watched write returned in its
// own result, for an occurrence no task event records.
type openings struct {
	mu   sync.Mutex
	byID map[string]string
}

// NoteOpening records, for the watch around the current write, the identity
// that the write's own result gives the occurrence it may have opened, such
// as a claim-failure record (approved plan, item 4: "Pass committed source
// identifiers ... from the committing result"). The writer calls it after
// its write returns and before it ends the watch. Without a watch it does
// nothing.
func NoteOpening(ctx context.Context, taskID, occurrence string) {
	holder, _ := ctx.Value(openingsKey{}).(*openings)
	if holder == nil || taskID == "" || occurrence == "" {
		return
	}
	holder.mu.Lock()
	defer holder.mu.Unlock()
	holder.byID[taskID] = occurrence
}

func (o *openings) get(taskID string) string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.byID[taskID]
}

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
func (s *Router) HoldUntilUnlocked(ctx context.Context) (context.Context, func()) {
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
func (s *Router) notifyOrHold(ctx context.Context, event Event) {
	if held, ok := ctx.Value(heldKey{}).(*heldNotifications); ok {
		held.mu.Lock()
		held.events = append(held.events, event)
		held.mu.Unlock()
		return
	}
	s.Notify(ctx, event)
}

// WatchTasks is the task hook seam (component-operator-notifications
// invariants 13 and 14). It returns a context for the caller's write and a
// function the caller runs with the write's result. The write's task event
// writers record each event they commit into the context's collector
// (store.WithOccurrenceCollector), so the write's own result names the
// events it committed and the actor of each.
//
// On success the function reads each task once, at the clock the watch
// started, and takes the identity of the live occurrence of its primary
// reason (LiveOccurrence). It notifies only when that identity is an event
// this write committed, or the identity this write's result gave through
// NoteOpening. The key and the actor come from that committed opening. So a
// reason that another write opened notifies nobody here, a write that
// leaves an open occurrence open notifies nobody, and a write that replaces
// an occurrence with a new one of the same reason notifies (approved plan,
// item 4: "Pass committed source identifiers and the recorded user actor
// from the committing result, never a later 'latest event' read or
// timestamp guess"). A failed or rolled-back write notifies nobody. A watch
// inside another watch of the same task does nothing, so one write notifies
// once.
//
// The same function also notifies each dependent whose live
// dependency_unsatisfiable occurrence is a marker this write committed.
//
// With mail disabled, or no reader, it reads nothing (invariant 11).
func (s *Router) WatchTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	noop := func(error) {}
	if !s.enabled() || s.Tasks == nil {
		return ctx, noop
	}
	outer, _ := ctx.Value(watchedTasksKey{}).(map[string]bool)
	clock := s.now()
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
		ids = append(ids, id)
	}
	holder, _ := ctx.Value(openingsKey{}).(*openings)
	if holder == nil {
		holder = &openings{byID: map[string]string{}}
		ctx = context.WithValue(ctx, openingsKey{}, holder)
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
			s.afterTaskWrite(ctx, id, collector, holder, clock)
		}
		if len(outer) == 0 {
			s.afterDependencyOutcome(ctx, watched, collector, clock)
		}
	}
}

// WatchNewTasks is WatchTasks for a write that creates the tasks. The rule
// is the same: a new task notifies only for an occurrence its create write
// committed, never for one a later write such as triage opened.
func (s *Router) WatchNewTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	return s.WatchTasks(ctx, taskIDs...)
}

// taskReason returns the notified reason and category of a task state, with
// the first merge as the completion.
func taskReason(state TaskState) (reason, category string, ok bool) {
	if state.State == core.TaskMerged {
		return ReasonMerged, CategoryCompletions, true
	}
	return TaskReasonCategory(state.Reason)
}

func (s *Router) afterTaskWrite(ctx context.Context, taskID string, collector *store.OccurrenceCollector, holder *openings, clock time.Time) {
	after, err := s.Tasks(ctx, taskID, clock)
	if err != nil {
		s.logf("notification not routed: the task read after the write failed. error=%q", logText(err))
		return
	}
	reason, category, ok := taskReason(after)
	if !ok || after.Occurrence == "" {
		return
	}
	actor := ""
	if id, isEvent := eventOccurrenceID(after.Occurrence); isEvent {
		opened, found := collector.Find(taskID, id)
		if !found {
			// Another write opened the live occurrence.
			return
		}
		actor = PersonActor(opened.ActorID, opened.Role)
	} else if holder.get(taskID) != after.Occurrence {
		return
	}
	s.notifyOrHold(ctx, s.taskEvent(taskID, after, reason, category, after.Occurrence, actor))
}

func (s *Router) afterDependencyOutcome(ctx context.Context, watched map[string]bool, collector *store.OccurrenceCollector, clock time.Time) {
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
		id, isEvent := eventOccurrenceID(after.Occurrence)
		if !isEvent {
			continue
		}
		opened, found := collector.Find(event.TaskID, id)
		if !found {
			// The dependent was already unsatisfiable from an earlier marker.
			continue
		}
		s.notifyOrHold(ctx, s.taskEvent(event.TaskID, after, after.Reason, CategoryFailures, after.Occurrence, PersonActor(opened.ActorID, opened.Role)))
	}
}

func (s *Router) taskEvent(taskID string, state TaskState, reason, category, occurrence, actor string) Event {
	return Event{
		WorkspaceID:  state.Workspace,
		Key:          TaskEventKey(taskID, reason, occurrence),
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

// TrustedAuthors returns the live trusted_authors list of a task's
// repository (req-risk-based-review AC-9.3), as the HTTP and dispatch
// next-action reads use it.
type TrustedAuthors func(ctx context.Context, task core.Task) ([]string, error)

// StoreTaskStates reads a task, its primary next action at now
// (component-next-action) with the live trusted-author list, and the live
// occurrence of its primary reason from its committed events, or from the
// claim-failure record of a claim-failure stall.
func StoreTaskStates(st store.Store, trusted TrustedAuthors) TaskStateReader {
	return func(ctx context.Context, taskID string, now time.Time) (TaskState, error) {
		task, err := st.GetTask(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		ctx = store.WithWorkspace(ctx, task.Workspace)
		action, err := store.ReadNextAction(ctx, st, taskID, store.NextActionOptions{Now: now.UTC(), CompactOnly: true, TrustedAuthors: trusted})
		if err != nil {
			return TaskState{}, err
		}
		state := TaskState{Workspace: task.Workspace, Title: task.Title, State: task.State, Reason: action.Kind, StallReason: action.Details.StallReason}
		if task.Assignee != nil {
			state.Assignee = task.Assignee.UserID
		}
		if action.CurrentOrder != nil {
			state.OrderID = action.CurrentOrder.ID
		}
		reason, _, ok := taskReason(state)
		if !ok {
			return state, nil
		}
		if reason == "stalled" && state.StallReason == "claim_failing" && state.OrderID != "" {
			records, err := st.ListWorkOrderClaimFailures(ctx, []string{state.OrderID})
			if err != nil {
				return TaskState{}, err
			}
			for _, record := range records {
				if record.WorkOrderID == state.OrderID {
					state.Occurrence = ClaimFailureOccurrence(record)
				}
			}
			return state, nil
		}
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		state.Occurrence = LiveOccurrence(reason, state.OrderID, events)
		return state, nil
	}
}

// StoreTaskOccurrence reads a task's notified reason and live occurrence
// for digest pruning at now, with dispatch_exhausted read as parked.
func StoreTaskOccurrence(read TaskStateReader, now func() time.Time) TaskOccurrence {
	return func(ctx context.Context, taskID string) (string, string, error) {
		state, err := read(ctx, taskID, now())
		if err != nil {
			return "", "", err
		}
		reason, _, ok := taskReason(state)
		if !ok {
			return state.Reason, "", nil
		}
		return reason, state.Occurrence, nil
	}
}
