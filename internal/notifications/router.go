package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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
	return store.PersonUserID(actorID, role)
}

// taskScoped reports whether a category follows the task scope filter
// (invariant 6; AC-3.2).
func taskScoped(category string) bool {
	return category == CategoryApprovals || category == CategoryFailures || category == CategoryCompletions
}

// actionRequired reports whether digest pruning checks the entry's subject
// (invariant 9; AC-2.3). Completions report a finished act and always stay,
// and forum entries are informational: invariant 9 names only approvals,
// failures, proposals, and feedback.
func actionRequired(category string) bool {
	return category != CategoryCompletions && category != CategoryForum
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
// person's current role in the event's workspace. subscriptions maps each
// person who holds an explicit subscription row on the event's task to the
// row's state; Notify reads it once per task event.
func (s *Router) route(ctx context.Context, e Event, recipient store.NotificationRecipient, subscriptions map[string]string) (string, store.NotificationPreferences, bool) {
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
		if ctx.Err() != nil {
			return "", store.NotificationPreferences{}, false
		}
		s.logf("notification not routed for one recipient: the preference read failed. workspace=%s category=%s%s", e.WorkspaceID, e.Category, errorField(e.Category, err))
		return "", store.NotificationPreferences{}, false
	}
	// Task scope applies to task categories only (invariant 6; AC-3.2).
	if taskScoped(e.Category) && !inTaskScope(EffectiveTaskScope(prefs, e.WorkspaceID), subscriptions[recipient.UserID]) {
		return "", store.NotificationPreferences{}, false
	}
	modes := EffectiveCategories(prefs,
		core.RoleAllows(recipient.Role, core.CapabilityOperateGates),
		core.RoleAllows(recipient.Role, core.CapabilityConfirmDocuments),
		core.RoleAllows(recipient.Role, core.CapabilityViewWorkspace))
	return modes[e.Category], prefs, true
}

// ForumPost is one committed Forum post as the Forum service's
// AfterForumPost hook passes it (component-operator-notifications v5
// invariant 19): the post kind (store.ForumPostThread or
// store.ForumPostComment), the workspace, the thread, the comment of a
// reply, the stored thread title, the recorded actor and author, and the
// resolved mentioned user IDs. It holds no body. The daemon copies the
// Forum service's value into it, so this package imports no Forum code.
type ForumPost struct {
	Kind             string
	WorkspaceID      string
	ThreadID         string
	CommentID        string
	ThreadTitle      string
	Actor            core.Actor
	Author           store.ForumAuthor
	MentionedUserIDs []string
}

// forumPostTimeout bounds the hook's reads and writes. The hook runs after
// the post commits, under a context detached from the request, so a slow
// store cannot hold it without end.
const forumPostTimeout = 30 * time.Second

// forumPostPerson is the person who posted, or empty for a Companion
// connection, which has no posting person (invariant 19). Only a recorded
// "user:<id>" actor with the human role is a person (invariant 14).
func forumPostPerson(post ForumPost) string {
	return PersonActor(post.Actor.ID, post.Actor.Role)
}

// forumMentions returns the resolved mentioned user IDs once each, in their
// first order, without blanks.
func forumMentions(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// AfterForumPost is the Forum service's post-commit hook
// (req-operator-notifications AC-6.1, AC-6.2; component-operator-notifications
// v5 invariants 5, 7, 11, 18, and 19; DEC-171(4), (6)). It returns nothing:
// every failure is logged and never reaches the post.
//
//  1. It records subscribed, when the person holds no row, for the person
//     who posted and for each person the post mentions. This runs with mail
//     disabled too, never changes a stored unsubscribed, and writes no row
//     for a Companion connection, an agent handle, or a connection's owner.
//     A failed write is logged and the others go on.
//  2. With mail enabled, it routes the post under the forum category to
//     its mentioned people and, for a comment, to the thread's subscribers,
//     each once. A mentioned person gets it even with a stored
//     unsubscribed. The person who posted gets none. Routing then applies
//     the active member and view_workspace check and the person's forum
//     mode, and reads no task scope or task subscription. A failed
//     subscriber read routes the mentions only.
//
// Routing changes no Inbox item or count.
func (s *Router) AfterForumPost(ctx context.Context, post ForumPost) {
	if s == nil {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logf("forum notification not routed: the hook stopped on an internal fault. workspace=%s", post.WorkspaceID)
		}
	}()
	e, ok := forumPostEvent(post)
	if !ok {
		s.logf("forum notification not routed: the post has no workspace, thread, or known kind. workspace=%s", post.WorkspaceID)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forumPostTimeout)
	defer cancel()
	ctx = store.WithWorkspace(store.WithActor(ctx, store.SystemActor("notifications")), post.WorkspaceID)
	mentioned := forumMentions(post.MentionedUserIDs)
	s.ensureForumSubscriptions(ctx, post, mentioned)
	if !s.enabled() {
		return
	}
	audience := make(map[string]bool, len(mentioned))
	for _, userID := range mentioned {
		audience[userID] = true
	}
	if post.Kind == store.ForumPostComment {
		s.addForumSubscribers(ctx, post, audience)
	}
	if len(audience) == 0 {
		return
	}
	e.audience = audience
	s.deliver(ctx, e)
}

// ensureForumSubscriptions records the automatic subscriptions of a post:
// the posting person first and then each mentioned person, once each
// (invariant 18).
func (s *Router) ensureForumSubscriptions(ctx context.Context, post ForumPost, mentioned []string) {
	if s.ForumSubscriptions == nil {
		return
	}
	people := mentioned
	if author := forumPostPerson(post); author != "" {
		people = forumMentions(append([]string{author}, mentioned...))
	}
	now := s.now()
	for _, userID := range people {
		if err := s.ForumSubscriptions.EnsureForumThreadSubscription(ctx, post.WorkspaceID, post.ThreadID, userID, now); err != nil {
			// Nothing repairs a missed automatic subscription (invariant 18).
			s.logf("forum subscription not recorded: the write failed. workspace=%s thread=%s error=%q", post.WorkspaceID, post.ThreadID, logText(err))
		}
	}
}

// addForumSubscribers adds the people who hold subscribed on the comment's
// thread. A failed read logs and adds nobody, so the audience is never
// wider than the mentions.
func (s *Router) addForumSubscribers(ctx context.Context, post ForumPost, audience map[string]bool) {
	if s.ForumSubscriptions == nil {
		return
	}
	rows, err := s.ForumSubscriptions.ListForumThreadSubscriptions(ctx, post.WorkspaceID, post.ThreadID)
	if err != nil {
		s.logf("forum notification for subscribers not routed: the subscription read failed, so only mentioned people are notified. workspace=%s thread=%s error=%q", post.WorkspaceID, post.ThreadID, logText(err))
		return
	}
	for _, row := range rows {
		if row.WorkspaceID == post.WorkspaceID && row.ThreadID == post.ThreadID && row.UserID != "" && row.State == store.ForumSubscriptionSubscribed {
			audience[row.UserID] = true
		}
	}
}

// inTaskScope applies a person's effective task scope to the person's
// explicit subscription state on the task, empty when the person holds no
// row (req-operator-notifications AC-3.2, AC-5.1; component-operator-
// notifications invariant 6; DEC-163(5)). Under all, every task is in scope
// except one the person unsubscribed from. Under subscribed, only a task the
// person is subscribed to is in scope. A scope that is not all reads as
// subscribed, the narrower scope.
func inTaskScope(scope, state string) bool {
	if scope == ScopeAll {
		return state != store.TaskSubscriptionUnsubscribed
	}
	return state == store.TaskSubscriptionSubscribed
}

// Task reasons of the category mapping (component-operator-notifications,
// Category mapping). Every other name is a next-action reason of
// component-next-action; parked and merged are task states.
const (
	ReasonParked  = "parked"
	ReasonMerged  = "merged"
	ReasonStalled = "stalled"
)

// TaskReasonCategory returns the category of a task's primary next-action
// reason, or false for a reason in no category, review_recovery included.
// dispatch_exhausted reads as parked, because a parked task notifies
// whichever of the two its next action reads.
func TaskReasonCategory(kind string) (reason, category string, ok bool) {
	switch kind {
	case "plan_approval", "plan_revision", "merge_approval", "merge_execution", "kit_change", "agent_question", "verification_disposition", "finding_dispute":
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
	case "kit_change":
		return "A pull request changes approved verification checks and waits for your decision."
	case "agent_question":
		return "An agent stopped and asks a question."
	case "verification_disposition":
		return "A verification result waits for your decision."
	case "finding_dispute":
		return "A finding dispute waits for your decision."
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
// workspace, title, state, primary next-action reason, the order the next
// action names with its stall reason, and the identity of the live
// occurrence of that reason (Occurrence; see LiveOccurrence). A merged task
// carries the identity of its merge. Routing reads who follows the task from
// its subscriptions when it routes the event, not from the task's assignee.
type TaskState struct {
	Workspace   string
	Title       string
	State       core.TaskState
	Reason      string
	OrderID     string
	StallReason string
	Occurrence  string
	// StallByClock is true when the task is stalled on OrderID only because
	// the read projects the clock onto stored state that no write changed: a
	// claimed order past its execution deadline or lease
	// (store.ProjectWorkOrderAt), or an order, timed out or queued, whose
	// scheduled automatic recovery came due: the stall walk skips an order
	// while that recovery is still ahead. A stall that a write already stored
	// is not by the clock.
	StallByClock bool
	// column, when set, returns the task's Board column from the task and
	// next action this read holds (store.BoardColumnFor). It reads the task's
	// latest stage only when it is called and the rule needs it, so a read
	// that renders no email adds no store read (component-operator-notifications
	// invariants 10, 11, and 15).
	column func(ctx context.Context) (BoardColumn, error)
}

// Column returns the task's Board column at this read, and false when the
// read prepared none.
func (s TaskState) Column(ctx context.Context) (BoardColumn, bool, error) {
	if s.column == nil {
		return "", false, nil
	}
	column, err := s.column(ctx)
	return column, err == nil, err
}

// station returns a resolver of the task's belt station at this read, or nil
// when the read prepared no column. An empty station is no belt.
func (s TaskState) station() func(ctx context.Context) (string, error) {
	if s.column == nil {
		return nil
	}
	state := s.State
	return func(ctx context.Context) (string, error) {
		column, err := s.column(ctx)
		if err != nil {
			return "", err
		}
		return stationFor(column, state), nil
	}
}

// BoardColumn and the Column constants are the store's Board columns under the
// names this package's callers use.
type BoardColumn = store.BoardColumn

const (
	ColumnTriage    = store.ColumnTriage
	ColumnPlan      = store.ColumnPlan
	ColumnImplement = store.ColumnImplement
	ColumnVerify    = store.ColumnVerify
	ColumnReview    = store.ColumnReview
	ColumnMerge     = store.ColumnMerge
	ColumnCompleted = store.ColumnCompleted
)

// boardColumn applies the Board's one column rule, so an email names the
// column the Board shows.
func boardColumn(state core.TaskState, nextStage core.Stage, kind string, latest func() (core.Stage, error)) (BoardColumn, error) {
	return store.BoardColumnFor(state, nextStage, kind, latest)
}

// stationFor returns the belt station of a Board column, or empty for no
// belt. A merged task's crate sits at Merge. Triage and a task closed without
// a merge show no belt (invariant 15).
func stationFor(column BoardColumn, state core.TaskState) string {
	switch column {
	case ColumnPlan:
		return StationPlan
	case ColumnImplement:
		return StationImplement
	case ColumnVerify:
		return StationVerify
	case ColumnReview:
		return StationReview
	case ColumnMerge:
		return StationMerge
	case ColumnCompleted:
		if state == core.TaskMerged {
			return StationMerge
		}
	}
	return ""
}

// latestStageReader returns the task's latest stage from its activity
// marker. A task with no marker has no latest stage.
func latestStageReader(ctx context.Context, st store.Store, workspace, taskID string) func() (core.Stage, error) {
	return func() (core.Stage, error) {
		markers, err := st.ListActivityMarkersForTasks(store.WithWorkspace(ctx, workspace), []string{taskID})
		if err != nil {
			return "", err
		}
		for _, marker := range markers {
			if marker.TaskID == taskID {
				return marker.LatestStage, nil
			}
		}
		return "", nil
	}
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
//
// A reason whose existing fold tracks more than one run at a time, such as
// the forge fold's separate surfaces or the check-status fold's head, sets
// live instead: its own fold over the task's events, which names the same
// occurrence the existing fold selects.
type occurrenceRule struct {
	opens  func(e core.Event, orderID string) bool
	resets func(e core.Event, orderID string) bool
	live   func(events []core.Event, scope OccurrenceScope) string
}

// OccurrenceScope is what an occurrence fold reads besides the task's
// events: the order the next action names, and the head the task's check
// status is folded at (store.CheckStatusHead).
type OccurrenceScope struct {
	OrderID   string
	CheckHead string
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

func anyStateChange(e core.Event, _ string) bool { return e.Kind == "task.state_changed" }

// orderEvent reports whether an order event belongs to the order the next
// action names. Order events carry the order's job ID.
func orderEvent(e core.Event, orderID string, kinds ...string) bool {
	return slices.Contains(kinds, e.Kind) && (orderID == "" || e.JobID == orderID)
}

// occurrenceRules maps each task reason of the category mapping to its
// opening events (approved plan, item 4, hook map and identifier table).
var occurrenceRules = map[string]occurrenceRule{
	"plan_approval":       {opens: transitionBy(core.TaskGateSpec)},
	"plan_revision":       {opens: transitionBy(core.TaskGatePlanRevision)},
	"merge_approval":      {opens: transitionBy(core.TaskGateMerge)},
	"review_bounce_limit": {opens: transitionBy(core.TaskStageBounceLimit)},
	"finding_dispute":     {opens: transitionBy(core.TaskGateFindingDispute)},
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
	"check_hold":               {live: checkHoldOccurrence},
	"kit_change":               {live: kitChangeOccurrence},
	"merge_conflict":           {live: mergeConflictOccurrence},
	"forge_failure":            {live: forgeFailureOccurrence},
	"dependency_unsatisfiable": {live: dependencyOccurrence},
	// stalled has no rule here: the hook compares the task's stall before
	// and after the write (stallBefore, afterStall), and digest pruning
	// matches a stored stall by its order (stalledStands).
}

// LiveOccurrence returns the identity of the live occurrence of reason from
// a task's committed events: the newest opening event for a reason whose
// openings replace each other, the first opening event since the last reset
// for a reason that stays open across later openings, or what the reason's
// own fold names. It returns empty when no committed event opened the
// reason.
func LiveOccurrence(reason string, scope OccurrenceScope, events []core.Event) string {
	rule, ok := occurrenceRules[reason]
	if !ok {
		return ""
	}
	sorted := inStoreOrder(events)
	if rule.live != nil {
		return rule.live(sorted, scope)
	}
	live := ""
	for _, event := range sorted {
		if rule.resets != nil && rule.resets(event, scope.OrderID) {
			live = ""
			continue
		}
		if !rule.opens(event, scope.OrderID) {
			continue
		}
		if rule.resets == nil || live == "" {
			live = eventOccurrence(event.ID)
		}
	}
	return live
}

// checkHoldOccurrence follows store.FoldCheckStatus: only the check-status
// events of the head the task's check status is folded at count. A hold
// stands from its first merge.check_hold until a merge.check_hold_cleared of
// that head, and a later hold of the same head, which replaces what the
// standing hold names, leaves the same occurrence open (approved plan,
// identifier table, check_hold: "Opening hold event ID, scoped to approved
// head"; hook map: "no emission on unchanged hold or deadline refresh").
func checkHoldOccurrence(events []core.Event, scope OccurrenceScope) string {
	if scope.CheckHead == "" {
		return ""
	}
	live := ""
	for _, event := range events {
		if event.Kind != store.EventCheckHold && event.Kind != store.EventCheckHoldCleared {
			continue
		}
		var payload struct {
			HeadSHA string `json:"head_sha"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil || payload.HeadSHA != scope.CheckHead {
			continue
		}
		if event.Kind == store.EventCheckHoldCleared {
			live = ""
		} else if live == "" {
			live = eventOccurrence(event.ID)
		}
	}
	return live
}

// kitChangeOccurrence names the event that made a change to approved checks
// wait for a person. A change recorded before the approval starts to wait with
// the approval, and a change found afterwards starts with its own record.
func kitChangeOccurrence(events []core.Event, scope OccurrenceScope) string {
	live, approved := "", false
	var changes []core.Event
	var standing *store.VerificationKitChangeObservation
	for _, event := range events {
		change, moved := readStateChange(event)
		switch {
		case moved:
			approved, live = change.To == string(core.TaskApproved), ""
		case slices.Contains(store.VerificationKitChangeEventKinds, event.Kind):
			changes = append(changes, event)
			standing = store.StandingVerificationKitChange(changes)
		default:
			continue
		}
		switch {
		case !approved || standing == nil || standing.HeadSHA != scope.CheckHead:
			live = ""
		case live == "" || event.Kind == store.VerificationKitChangeHeldEvent:
			live = eventOccurrence(event.ID)
		}
	}
	return live
}

// mergeConflictOccurrence follows store.MergeConflictDispatchState: every
// merge.blocked starts a new conflict episode for its head pair, a
// merge.conflict_cleared ends the episode, and the first
// merge.conflict_dispatch_exhausted of the episode's head pair opens the
// occurrence (approved plan, identifier table, merge_conflict: "Opening
// actionable exhaustion event ID, with conflict episode head pair"). An
// episode exhausted only by its count of failed fix orders has no exhaustion
// event yet, so no committed event opened it.
func mergeConflictOccurrence(events []core.Event, _ OccurrenceScope) string {
	pair := func(event core.Event) (string, bool) {
		var payload struct {
			ApprovedHead string `json:"approved_head"`
			NewHead      string `json:"new_head"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			return "", false
		}
		return payload.ApprovedHead + "\x00" + payload.NewHead, true
	}
	episode, inside, live := "", false, ""
	for _, event := range events {
		switch event.Kind {
		case "merge.conflict_cleared":
			inside, live = false, ""
		case "merge.blocked":
			episode, inside = pair(event)
			live = ""
		case "merge.conflict_dispatch_exhausted":
			if heads, ok := pair(event); inside && ok && heads == episode && live == "" {
				live = eventOccurrence(event.ID)
			}
		}
	}
	return live
}

// dependencyOccurrence follows the dependency blockers the next action reads
// (store ListDependencyBlockers): a dependency is unsatisfiable from the
// task.dependency_unsatisfiable marker of its terminal outcome until its
// task.dependency_removed, and comes back with a later task.dependency_added
// of the same dependency, whose marker the store does not append again. The
// occurrence is the run in which at least one dependency is unsatisfiable,
// opened by the marker that started the run: a second marker in the run
// leaves it open, and only the removal of the last unsatisfiable dependency
// ends it (approved plan, identifier table, dependency_unsatisfiable: "Newly
// appended `task.dependency_unsatisfiable` event ID for that dependent
// task"). A task state change does not end the run, as it does not change
// the blockers.
func dependencyOccurrence(events []core.Event, _ OccurrenceScope) string {
	markers := map[string]int64{}
	unsatisfiable := map[string]bool{}
	live := ""
	for _, event := range events {
		var payload struct {
			DependsOnTaskID string `json:"depends_on_task_id"`
		}
		if json.Unmarshal(event.Payload, &payload) != nil {
			payload.DependsOnTaskID = ""
		}
		dependency := payload.DependsOnTaskID
		switch event.Kind {
		case "task.dependency_unsatisfiable":
			if _, seen := markers[dependency]; !seen {
				markers[dependency] = event.ID
			}
			unsatisfiable[dependency] = true
			if live == "" {
				live = eventOccurrence(event.ID)
			}
		case "task.dependency_removed":
			delete(unsatisfiable, dependency)
			if len(unsatisfiable) == 0 {
				live = ""
			}
		case "task.dependency_added":
			if marker, seen := markers[dependency]; seen {
				unsatisfiable[dependency] = true
				if live == "" {
					live = eventOccurrence(marker)
				}
			}
		}
	}
	return live
}

// forgeSurface is one open failure in the forge fold: the event that opened
// its run and the time of its newest failure, by which
// store.LatestForgeFailure selects the actionable one.
type forgeSurface struct {
	opened   int64
	at       time.Time
	conflict bool
}

func (f *forgeSurface) failed(event core.Event) *forgeSurface {
	if f == nil {
		return &forgeSurface{opened: event.ID, at: event.At}
	}
	f.at = event.At
	return f
}

// forgeFailureOccurrence follows store.LatestForgeFailure event for event. It
// keeps the GitHub issue publication, each review order's publication, the
// merge, and the conflict recovery as separate surfaces, each open from its
// first failure until the event that answers that surface alone, and
// selects the surface LatestForgeFailure selects: the one with the newest
// failure, with ties going to the surface considered first. The occurrence is
// the event that opened the selected surface's run, not its last retry
// (approved plan, identifier table, forge_failure: "Opening publication/merge
// failure event ID, not the last retry event"). So a failure of one surface
// never stands for another, and an answer to one surface leaves another
// surface's run open.
//
// A stopped verification summary is one more surface for each pull request, open
// from the failure that planned no further attempt until a retry, a publication
// or a newer summary of that pull request. An open stop is selected before every
// other failure, because only its own retry answers it.
//
// A selected conflict surface is a merge-conflict event, not a publication or
// merge failure. Its identity, "conflict-event-<id>", is no task event
// identity, so the hook sends nothing for it, as before (hook map,
// forge_failure: "Do not send again for the same event already mapped as a
// conflict"), and digest pruning still sees the change of surface.
func forgeFailureOccurrence(events []core.Event, _ OccurrenceScope) string {
	var issue, merge, conflict *forgeSurface
	reviews := map[string]*forgeSurface{}
	mergeHead, submittedHead := "", ""
	submitted := map[string]bool{}
	stops := map[string]*forgeSurface{}
	generations := map[string]int{}
	for _, event := range events {
		var payload struct {
			ReviewWorkOrderID  string `json:"review_work_order_id"`
			WorkOrderID        string `json:"work_order_id"`
			ForgeErrorCategory string `json:"forge_error_category"`
			LastError          string `json:"last_error"`
			Error              string `json:"error"`
			Automatic          bool   `json:"automatic"`
			HeadSHA            string `json:"head_sha"`
			ExpectedHeadSHA    string `json:"expected_head_sha"`
		}
		// The same fields as LatestForgeFailure's, so a payload decodes
		// here exactly when it decodes there.
		decoded := json.Unmarshal(event.Payload, &payload) == nil
		reviewKey := payload.ReviewWorkOrderID
		if reviewKey == "" {
			reviewKey = event.JobID
		}
		switch event.Kind {
		case "github_issue.publication_failed":
			if decoded {
				issue = issue.failed(event)
			}
		case "github_issue.publication_published":
			issue = nil
		case "review.publication_failed":
			if decoded {
				reviews[reviewKey] = reviews[reviewKey].failed(event)
			}
		case "review.publication_published":
			if decoded {
				delete(reviews, reviewKey)
			}
		case "merge.failed":
			if decoded {
				merge = merge.failed(event)
				mergeHead = strings.TrimSpace(payload.HeadSHA)
				if mergeHead == "" {
					mergeHead = strings.TrimSpace(payload.ExpectedHeadSHA)
				}
				if mergeHead == "" {
					mergeHead = submittedHead
				}
			}
		case store.VerificationDeliveryPlannedEvent, store.VerificationDeliveryFailedEvent, store.VerificationDeliveryRetryEvent, store.VerificationDeliveryPublishedEvent:
			// The same fields as LatestForgeFailure's, for the same reason.
			var delivery struct {
				PRKey           string `json:"pr_key"`
				Generation      int    `json:"generation"`
				ErrorClass      string `json:"error_class"`
				AppPermission   bool   `json:"app_permission"`
				WorkspaceID     string `json:"workspace_id"`
				Repository      string `json:"repository"`
				AutomaticRounds int    `json:"automatic_rounds"`
				NextAttemptAt   string `json:"next_attempt_at"`
			}
			if json.Unmarshal(event.Payload, &delivery) != nil || delivery.PRKey == "" || delivery.Generation < generations[delivery.PRKey] {
				continue
			}
			generations[delivery.PRKey] = delivery.Generation
			if event.Kind == store.VerificationDeliveryFailedEvent && delivery.NextAttemptAt == "" {
				stops[delivery.PRKey] = stops[delivery.PRKey].failed(event)
			} else {
				delete(stops, delivery.PRKey)
			}
		case "merge.confirmed", "merge.reconciled":
			merge, mergeHead = nil, ""
		case "merge.conflict_fix_dispatched":
			conflict = nil
			if decoded && strings.TrimSpace(payload.WorkOrderID) != "" {
				merge, mergeHead = nil, ""
			}
		case "merge.blocked", "merge.conflict_cleared":
			conflict = nil
		case "work_order.updated":
			id, head, ok := implementationSubmission(event)
			if !ok || submitted[id] {
				continue
			}
			submitted[id] = true
			submittedHead = head
			if merge != nil && head != mergeHead {
				merge, mergeHead = nil, ""
			}
		case "merge.conflict_recovery_blocked", "merge.conflict_dispatch_exhausted":
			if decoded {
				conflict = conflict.failed(event)
				conflict.conflict = true
			}
		}
	}
	var latest *forgeSurface
	consider := func(candidate *forgeSurface) {
		if candidate != nil && (latest == nil || candidate.at.After(latest.at)) {
			latest = candidate
		}
	}
	for _, key := range slices.Sorted(maps.Keys(stops)) {
		consider(stops[key])
	}
	if latest != nil {
		return eventOccurrence(latest.opened)
	}
	consider(issue)
	// LatestForgeFailure reads review surfaces in map order, so two review
	// failures at the same instant have no fixed winner there; here the
	// earlier-opened one is considered first.
	keys := make([]string, 0, len(reviews))
	for key := range reviews {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmpInt64(reviews[a].opened, reviews[b].opened) })
	for _, key := range keys {
		consider(reviews[key])
	}
	consider(merge)
	consider(conflict)
	switch {
	case latest == nil:
		return ""
	case latest.conflict:
		return "conflict-" + eventOccurrence(latest.opened)
	}
	return eventOccurrence(latest.opened)
}

// implementationSubmission reads the order ID and head of a
// work_order.updated event that records an implement order submitted with a
// head, as store.LatestForgeFailure reads it.
func implementationSubmission(event core.Event) (string, string, bool) {
	if event.Kind != "work_order.updated" {
		return "", "", false
	}
	var order struct {
		ID      string              `json:"id"`
		Stage   core.Stage          `json:"stage"`
		State   core.WorkOrderState `json:"state"`
		HeadSHA string              `json:"head_sha"`
	}
	if json.Unmarshal(event.Payload, &order) != nil || order.Stage != core.StageImplement || order.State != core.WorkOrderSubmitted {
		return "", "", false
	}
	id, head := strings.TrimSpace(order.ID), strings.TrimSpace(order.HeadSHA)
	if id == "" || head == "" {
		return "", "", false
	}
	return id, head, true
}

// inStoreOrder returns events in the order every backend's ListEvents and
// check-status read return them and the store folds read them: by time,
// then by ID (CodeRabbit thread on router.go:307).
func inStoreOrder(events []core.Event) []core.Event {
	sorted := slices.Clone(events)
	slices.SortFunc(sorted, func(a, b core.Event) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return cmpInt64(a.ID, b.ID)
	})
	return sorted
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
	byID map[string]noted
}

// noted is an identity a write's result gave, with the person actor of that
// write, if any.
type noted struct {
	occurrence, actor string
}

// NoteOpening records, for the watch around the current write, the identity
// that the write's own result gives the occurrence it may have opened, such
// as a claim-failure record (approved plan, item 4: "Pass committed source
// identifiers ... from the committing result"). The writer calls it after
// its write returns and before it ends the watch. Without a watch it does
// nothing.
//
// The opening also carries the person actor the write ran as, read from the
// write's own context: the authenticated person of an MCP claim that
// records a claim failure, and none for a system action, so self-action
// suppression covers an opening no task event records (component-operator-
// notifications invariant 14: "passes the occurrence with its stored
// identifiers and its recorded user actor, if any"; CodeRabbit thread on
// workorder/service.go:387).
func NoteOpening(ctx context.Context, taskID, occurrence string) {
	holder, _ := ctx.Value(openingsKey{}).(*openings)
	if holder == nil || taskID == "" || occurrence == "" {
		return
	}
	actor := store.ActorFromContext(ctx)
	holder.mu.Lock()
	defer holder.mu.Unlock()
	holder.byID[taskID] = noted{occurrence: occurrence, actor: PersonActor(actor.ID, actor.Role)}
}

func (o *openings) get(taskID string) noted {
	if o == nil {
		return noted{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.byID[taskID]
}

type heldKey struct{}

// heldWork is the hook work of watched writes made while the caller holds a
// task side-effect lock.
type heldWork struct {
	mu       sync.Mutex
	work     []func(context.Context)
	released bool
	// clock and before are the stall reads HoldUntilUnlocked took before the
	// lock, one per task it names.
	clock  time.Time
	before map[string]stallBefore
}

// HoldUntilUnlocked returns a context for the callback of a task side-effect
// lock and the function to run once the lock is released. A watch whose
// write runs under that context does no hook work when its write returns:
// its task and occurrence reads, its routing reads, and its queue appends
// all run when release runs, after the lock is released and with the
// context the caller had before it took the lock, which holds no locked
// connection (approved plan, item 4: "The hook runs outside the existing
// transaction and side-effect lock"; review finding 3). The reads still use
// the clock the watch started at, and the write's own committed events still
// decide whether it notifies. A held context inside another held context
// adds to the outer one. Work added after release runs at once.
//
// Before the caller takes the lock, it reads whether each named task is
// stalled, at one clock, for the stall comparison of the watches under the
// lock (stallBefore). So the before read also runs outside the lock
// (operator decision of 2026-12-08: "The first read is taken before the task
// lock, so nothing of the hook runs under the lock").
func (s *Router) HoldUntilUnlocked(ctx context.Context, taskIDs ...string) (context.Context, func()) {
	if !s.enabled() {
		return ctx, func() {}
	}
	if _, ok := ctx.Value(heldKey{}).(*heldWork); ok {
		return ctx, func() {}
	}
	held := &heldWork{clock: s.now(), before: map[string]stallBefore{}}
	if s.Tasks != nil {
		for _, id := range taskIDs {
			if id != "" {
				held.before[id] = s.readStallBefore(ctx, id, held.clock)
			}
		}
	}
	unlocked := context.WithoutCancel(ctx)
	ctx = context.WithValue(ctx, heldKey{}, held)
	return ctx, func() {
		held.mu.Lock()
		work := held.work
		held.work, held.released = nil, true
		held.mu.Unlock()
		// A routing barrier around the lock's caller holds each step until
		// the caller's automatic subscriptions are recorded (HoldRouting).
		for _, run := range work {
			runRouting(unlocked, run)
		}
	}
}

// heldBefore returns the stall read HoldUntilUnlocked took for a task before
// the lock, with its clock. A held context that read no such task, because
// the lock's caller did not name it, reports false.
func heldBefore(ctx context.Context, taskID string) (stallBefore, time.Time, bool) {
	held, ok := ctx.Value(heldKey{}).(*heldWork)
	if !ok {
		return stallBefore{}, time.Time{}, false
	}
	before, read := held.before[taskID]
	return before, held.clock, read
}

func isHeld(ctx context.Context) bool {
	_, ok := ctx.Value(heldKey{}).(*heldWork)
	return ok
}

// stallBefore is what the stall comparison knows about a task just before a
// write: whether its primary reason was stalled, and on which order. known is
// false when no read could be taken outside a lock, or the read failed; then
// the write opens no stall notification.
type stallBefore struct {
	known   bool
	stalled bool
	orderID string
	// byClock is true when the stall the read showed exists only because
	// the read projects the clock onto unchanged stored state
	// (TaskState.StallByClock).
	byClock bool
}

// readStallBefore reads whether a task is stalled at clock. A task that does
// not exist yet is not stalled.
func (s *Router) readStallBefore(ctx context.Context, taskID string, clock time.Time) stallBefore {
	state, err := s.Tasks(ctx, taskID, clock)
	if errors.Is(err, store.ErrNotFound) {
		return stallBefore{known: true}
	}
	if err != nil {
		s.logf("notification stall comparison skipped: the task read before the write failed. error=%q", logText(err))
		return stallBefore{}
	}
	reason, _, ok := taskReason(state)
	return stallBefore{known: true, stalled: ok && reason == ReasonStalled, orderID: state.OrderID, byClock: state.StallByClock}
}

// holdUntilUnlocked queues work for the release of the enclosing side-effect
// lock and reports true, or reports false when no lock holds it.
func holdUntilUnlocked(ctx context.Context, work func(context.Context)) bool {
	held, ok := ctx.Value(heldKey{}).(*heldWork)
	if !ok {
		return false
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	if held.released {
		return false
	}
	held.work = append(held.work, work)
	return true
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
// reason (LiveOccurrence). When the write ran under a held side-effect lock
// (HoldUntilUnlocked), that read and everything after it run when the lock
// is released. It notifies only when that identity is an event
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
// The stalled reason is the exception: its opening depends on claimant
// availability and on refusals derived at read time, which no event records,
// so the watch also reads each task just before the write, at the same
// clock, and notifies a stall only when this write turned it on (afterStall;
// operator decision of 2026-12-08). Under a held lock that read is the one
// HoldUntilUnlocked took before the lock.
//
// The same function also notifies each dependent whose live
// dependency_unsatisfiable occurrence is a marker this write committed.
//
// With mail disabled, or no reader, it reads nothing (invariant 11). It
// still gives the write's context the assignment hook of the router's store,
// so an assignment records its assignee's subscription (AC-5.3).
//
// Under a routing barrier (HoldRouting) the after-write work of a
// successful write waits for the barrier's release.
func (s *Router) WatchTasks(ctx context.Context, taskIDs ...string) (context.Context, func(error)) {
	noop := func(error) {}
	// An assignment the write commits subscribes its assignee, with mail
	// disabled too (withAssignmentSubscriptions).
	ctx = s.withAssignmentSubscriptions(ctx)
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
	// The stall comparison reads each task before the write, at the clock
	// the after read uses. Under a held lock that read was taken by
	// HoldUntilUnlocked before the lock, and its clock is used for both
	// reads; a task it did not read gets no stall notification from this
	// write, because no read may run under the lock.
	before := map[string]stallBefore{}
	for _, id := range ids {
		if read, heldClock, ok := heldBefore(ctx, id); ok {
			before[id], clock = read, heldClock
		}
	}
	if !isHeld(ctx) {
		for _, id := range ids {
			before[id] = s.readStallBefore(ctx, id, clock)
		}
	}
	holder, _ := ctx.Value(openingsKey{}).(*openings)
	if holder == nil {
		holder = &openings{byID: map[string]noted{}}
		ctx = context.WithValue(ctx, openingsKey{}, holder)
	}
	ctx = context.WithValue(ctx, watchedTasksKey{}, watched)
	ctx, collector := store.WithOccurrenceCollector(ctx)
	return ctx, func(err error) {
		if err != nil {
			return
		}
		work := func(run context.Context) {
			defer func() {
				if recover() != nil {
					s.logf("notification not routed: the task hook stopped on an internal fault")
				}
			}()
			for _, id := range ids {
				s.afterTaskWrite(run, id, collector, holder, clock, before[id])
			}
			if len(outer) == 0 {
				s.afterDependencyOutcome(run, watched, collector, clock)
			}
		}
		// Under a held side-effect lock, every read and queue append of the
		// hook waits for the lock's release. Under a routing barrier it
		// waits for the barrier's release (HoldRouting).
		if !holdUntilUnlocked(ctx, work) {
			runRouting(ctx, work)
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

func (s *Router) afterTaskWrite(ctx context.Context, taskID string, collector *store.OccurrenceCollector, holder *openings, clock time.Time, before stallBefore) {
	after, err := s.Tasks(ctx, taskID, clock)
	if err != nil {
		s.logf("notification not routed: the task read after the write failed. error=%q", logText(err))
		return
	}
	reason, category, ok := taskReason(after)
	if ok && reason == ReasonStalled {
		s.afterStall(ctx, taskID, after, collector, holder, before)
		return
	}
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
	} else if holder.get(taskID).occurrence != after.Occurrence {
		return
	}
	s.Notify(ctx, s.taskEvent(taskID, after, reason, category, after.Occurrence, actor))
}

// afterStall notifies a stall only when this write turned it on: the task
// was not stalled on the same order just before the write, at the same
// clock, and this write committed the identity of the opening (operator
// decision of 2026-12-08: "Read whether the task is stalled just before the
// write and again after it, and notify when the write turned the stall
// on"; approved plan, item 4: "Compare the primary next action before and
// after the committed write, with the established precedence and the same
// clock for the comparison"; hook map, stalled: "Only a committed change
// counts"). A write on a task already stalled on that order leaves the
// stall open and notifies nobody, and so does a change of time or of
// claimant availability, which no write commits.
//
// The identity is the order plus this write's opening event (identifier
// table, stalled: "Work order ID plus opening write event ID"): the first
// event this write committed on the stalled order, else its first
// assignment event, else its first event on the task. A claim-failure stall,
// which no event records, takes the claim-failure record this write returned
// ("For the claim-failure projection use its persisted first-crossing marker
// identity if there is no event row"). A write that committed neither
// notifies nobody.
func (s *Router) afterStall(ctx context.Context, taskID string, after TaskState, collector *store.OccurrenceCollector, holder *openings, before stallBefore) {
	if !before.known || after.OrderID == "" {
		return
	}
	if before.stalled && before.orderID == after.OrderID && !(before.byClock && persistsClockStall(collector, taskID, after.OrderID)) {
		return
	}
	identity, actor := "", ""
	if opening := holder.get(taskID); opening.occurrence != "" && stalledOrderOf(opening.occurrence) == after.OrderID {
		identity, actor = opening.occurrence, opening.actor
	} else if opened, ok := stallOpening(collector, taskID, after.OrderID); ok {
		identity, actor = StallOccurrence(after.OrderID, opened.ID), PersonActor(opened.ActorID, opened.Role)
	} else {
		return
	}
	s.Notify(ctx, s.taskEvent(taskID, after, ReasonStalled, CategoryFailures, identity, actor))
}

// clockStallKinds are the order events of a write that persists a stall the
// read before the write could already show only by projecting the clock
// onto stored state: an execution timeout and a claim expiry, which the
// order read projects from a claimed order past its deadline or lease
// (store.ProjectWorkOrderAt), and an automatic recovery's exhaustion, whose
// order, timed out or queued, the projection shows as stalled once its
// scheduled recovery comes due. The store commits each one only when the stored order
// changes, so an unchanged pass commits none.
var clockStallKinds = []string{"work_order.timed_out", "work_order.expired", "work_order.recovery_exhausted"}

// persistsClockStall reports whether this write committed, on the stalled
// order, the event that persists a stall the read before the write showed
// only through the clock. Then the stall's appearance before the write was
// a change of time alone, which never notifies, and this write is the
// listed write that opens it (component-operator-notifications invariant
// 13: "A change of time or of claimant availability alone, with no such
// write, never notifies. For `stalled`, the writes include at least an
// order-clock timeout, a claim expiry, a recovery result or refusal ...";
// CodeRabbit thread on router.go:934). A timeout that schedules a recovery
// leaves no stall after the write, so it still notifies nobody. The caller
// applies it only when the read before the write showed the stall by the
// clock (TaskState.StallByClock): a stall that a write already stored and
// that stays open, such as a release that used up the attempt retries
// followed by a recovery exhaustion on the same order, notifies nobody again
// (invariant 13: "A later write that leaves the same occurrence open
// notifies nobody"; CodeRabbit thread on router.go:965).
func persistsClockStall(collector *store.OccurrenceCollector, taskID, orderID string) bool {
	for _, event := range collector.Events() {
		if event.TaskID == taskID && event.JobID == orderID && slices.Contains(clockStallKinds, event.Kind) {
			return true
		}
	}
	return false
}

// stallOpening picks the opening event of a stall from this write's
// committed events on the task.
func stallOpening(collector *store.OccurrenceCollector, taskID, orderID string) (store.CommittedTaskEvent, bool) {
	var own []store.CommittedTaskEvent
	for _, event := range collector.Events() {
		if event.TaskID == taskID {
			own = append(own, event)
		}
	}
	// The collector keeps the write's events in the order the write appended
	// them, which is their store order; no numeric ID decides which is first.
	for _, match := range []func(store.CommittedTaskEvent) bool{
		func(e store.CommittedTaskEvent) bool { return e.JobID == orderID },
		func(e store.CommittedTaskEvent) bool {
			return e.Kind == "task.assignee.set" || e.Kind == "task.assignee.cleared"
		},
		func(store.CommittedTaskEvent) bool { return true },
	} {
		for _, event := range own {
			if match(event) {
				return event, true
			}
		}
	}
	return store.CommittedTaskEvent{}, false
}

// StallOccurrence is the identity of a stall that a task event opened: the
// order and the event, "stall-<order>-event-<id>".
func StallOccurrence(orderID string, eventID int64) string {
	return "stall-" + orderID + "-" + eventOccurrence(eventID)
}

// stalledOrderOf reads the order back from a stored stall identity, either
// form, and the event ID of the event form.
func stalledOrderOf(occurrence string) string {
	order, _ := parseStall(occurrence)
	return order
}

func parseStall(occurrence string) (order string, eventID int64) {
	if rest, ok := strings.CutPrefix(occurrence, "stall-"); ok {
		i := strings.LastIndex(rest, "-event-")
		if i <= 0 {
			return "", 0
		}
		id, isEvent := eventOccurrenceID(rest[i+1:])
		if !isEvent {
			return "", 0
		}
		return rest[:i], id
	}
	if rest, ok := strings.CutPrefix(occurrence, "claim-failure-"); ok {
		if i := strings.LastIndex(rest, "-"); i > 0 {
			return rest[:i], 0
		}
	}
	return "", 0
}

// liveStall is the live stall as the digest flush compares it: the order the
// next action names. It is a comparison value and is never stored.
func liveStall(orderID string) string { return "live-stall|" + orderID }

// stalledStands reports whether a stored stall entry is for the order the
// task is stalled on now (operator decision of 2026-12-08 05:40:56Z: "At
// send time the digest shows a stalled task once, if it is stalled now on
// that work order, described by its current stall. Older entries for the
// same order fold into that one line, and entries for an order that is no
// longer stalled are dropped"). An entry written for an earlier stall of the
// same order stands too; the flush folds it into the one line that the
// current stall describes (FlushDigest, foldStalls), which is the cost the
// operator accepted.
func stalledStands(stored, live string) bool {
	order, ok := strings.CutPrefix(live, "live-stall|")
	return ok && order != "" && stalledOrderOf(stored) == order
}

// stallSummary is the digest line of a stall, from the stall reason the
// next action states now.
func stallSummary(stallReason string) string {
	switch stallReason {
	case "timed_out":
		return "Work on the task stopped: the work order ran past its time limit."
	case "automatic_recovery_exhausted":
		return "Work on the task stopped: automatic recovery of the work order is used up."
	case "retry_suppressed":
		return "Work on the task stopped: automatic retries of the work order stopped."
	case "unclaimable":
		return "Work on the task stopped: no agent can claim the work order."
	case "claim_failing":
		return "Work on the task stopped: claims of the work order keep failing."
	case "dispatch_failing":
		return "Work on the task stopped: attempts at the work order keep failing."
	}
	return reasonSummary(ReasonStalled)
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
		s.Notify(ctx, s.taskEvent(event.TaskID, after, after.Reason, CategoryFailures, after.Occurrence, PersonActor(opened.ActorID, opened.Role)))
	}
}

func (s *Router) taskEvent(taskID string, state TaskState, reason, category, occurrence, actor string) Event {
	return Event{
		WorkspaceID: state.Workspace,
		Key:         TaskEventKey(taskID, reason, occurrence),
		ActorUserID: actor,
		Category:    category,
		SubjectType: SubjectTask,
		SubjectID:   taskID,
		Title:       state.Title,
		Summary:     reasonSummary(reason),
		TargetPath:  TaskPath(state.Workspace, taskID),
		station:     state.station(),
	}
}

// TrustedAuthors returns the live trusted_authors list of a task's
// repository (req-risk-based-review AC-9.3), as the HTTP and dispatch
// next-action reads use it.
type TrustedAuthors func(ctx context.Context, task core.Task) ([]string, error)

// NextActionInputs returns the options of the next-action read that the
// hook's read before a write, its read after the write, and the digest flush
// share: one place, so the three reads always use the same inputs. The
// reader sets Now to the read's clock and CompactOnly, whose compact fields
// are projected from the same input as a full read (component-next-action
// invariant 15).
type NextActionInputs func(ctx context.Context) store.NextActionOptions

// InboxInputs are the inputs the product's own next-action reads pass that
// decide a task's reason, order, and stall: the live trusted-author list, as
// the inbox's statement read passes it, and no live-claimant view, which no
// product read supplies today (store.NextActionOptions.LiveClaimants is set by
// no caller). The inbox selects and counts its rows with a read for no caller
// (store.ListCallerAttentionTaskPage, the attention count). The caller view
// its statement read adds, Capabilities, CallerUserID, and the HTTP server's
// last-known MergeReadiness peek, words the choices and details of the
// statement and never changes its reason, order, or stall reason
// (nextaction/choices.go, project.go:379), so a read made for no one before
// routing passes none of it (review finding 2, round 3; operator answer of
// 2026-12-08: notifications read a task with the same inputs the inbox
// uses).
func InboxInputs(trusted TrustedAuthors) NextActionInputs {
	return func(context.Context) store.NextActionOptions {
		return store.NextActionOptions{TrustedAuthors: trusted}
	}
}

// StoreTaskStates is StoreTaskStatesWith the inbox inputs.
func StoreTaskStates(st store.Store, trusted TrustedAuthors) TaskStateReader {
	return StoreTaskStatesWith(st, InboxInputs(trusted))
}

// StoreTaskStatesWith reads a task, its primary next action at now
// (component-next-action) with the given inputs, and the live occurrence of
// its primary reason from its committed events. For a stall it reads the
// order the task is stalled on.
func StoreTaskStatesWith(st store.Store, inputs NextActionInputs) TaskStateReader {
	return func(ctx context.Context, taskID string, now time.Time) (TaskState, error) {
		task, err := st.GetTask(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		ctx = store.WithWorkspace(ctx, task.Workspace)
		opts := inputs(ctx)
		opts.Now, opts.CompactOnly = now.UTC(), true
		// Project stored orders at the hook clock, not the later read clock, so
		// crossing a deadline during this read cannot send a duplicate stall.
		storedOrders, err := st.ListTaskWorkOrdersStored(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		orders := make([]core.WorkOrder, len(storedOrders))
		for i, order := range storedOrders {
			orders[i] = store.ProjectWorkOrderAt(order, opts.Now)
		}
		action, err := store.ReadNextActionForTask(ctx, st, task, orders, opts)
		if err != nil {
			return TaskState{}, err
		}
		state := TaskState{Workspace: task.Workspace, Title: task.Title, State: task.State, Reason: action.Kind, StallReason: action.Details.StallReason}
		// The column reads the task and next action of this read; only the
		// latest stage is read later, and only when the rule needs it.
		taskState, nextStage, kind, workspace := task.State, task.NextStage, action.Kind, task.Workspace
		state.column = func(ctx context.Context) (BoardColumn, error) {
			return store.BoardColumnFor(taskState, nextStage, kind, latestStageReader(ctx, st, workspace, taskID))
		}
		if action.CurrentOrder != nil {
			state.OrderID = action.CurrentOrder.ID
		}
		reason, _, ok := taskReason(state)
		if !ok {
			return state, nil
		}
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			return TaskState{}, err
		}
		if reason == ReasonStalled {
			for _, order := range storedOrders {
				if order.ID == state.OrderID {
					recoveryDue := !order.NextAutomaticRecoveryAt.IsZero() && !order.NextAutomaticRecoveryAt.After(now)
					state.StallByClock = order.ClaimExpiryUnpersisted || order.State == core.WorkOrderClaimed || recoveryDue
					break
				}
			}
			state.Occurrence = liveStall(state.OrderID)
			return state, nil
		}
		state.Occurrence = LiveOccurrence(reason, OccurrenceScope{OrderID: state.OrderID, CheckHead: store.CheckStatusHead(task)}, events)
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
