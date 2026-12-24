package store

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// LifecycleAuditViolation is an observed event edge absent from the canonical
// lifecycle transition tables (component-task-lifecycle). Auditing is read-only:
// callers decide whether a discrepancy is historical corruption or requires a
// governing-authority amendment.
//
// From and Command are the values the audit judged, which can be a resolved
// state and an inferred command. RecordedFrom and RecordedCommand are the
// values the event itself holds, empty when it holds none, and PriorState is
// the state the earlier history resolves to.
type LifecycleAuditViolation struct {
	Space           core.LifecycleSpace `json:"space"`
	Entity          string              `json:"entity"`
	TaskID          string              `json:"task_id"`
	EventID         int64               `json:"event_id"`
	From            string              `json:"from"`
	RecordedFrom    string              `json:"recorded_from"`
	PriorState      string              `json:"prior_state"`
	Command         string              `json:"command"`
	RecordedCommand string              `json:"recorded_command"`
	To              string              `json:"to"`
	Reason          string              `json:"reason"`
}

// AuditLifecycleHistory folds task and work-order lifecycle events without
// mutating projections or history (component-task-lifecycle). Pre-command task events are
// accepted only when their recorded edge exists in the canonical table.
func AuditLifecycleHistory(events []core.Event) []LifecycleAuditViolation {
	ordered := append([]core.Event(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].At.Equal(ordered[j].At) {
			return ordered[i].ID < ordered[j].ID
		}
		return ordered[i].At.Before(ordered[j].At)
	})
	fold := NewLifecycleAuditFold()
	for _, event := range ordered {
		fold.Observe(event)
	}
	return fold.Violations()
}

// LifecycleAuditFold is AuditLifecycleHistory one event at a time, so a store
// can audit a workspace from a cursor and never hold all of its payloads.
type LifecycleAuditFold struct {
	taskStates      map[string]core.TaskState
	workOrderStates map[string]core.WorkOrderState
	violations      []LifecycleAuditViolation
}

func NewLifecycleAuditFold() *LifecycleAuditFold {
	return &LifecycleAuditFold{taskStates: map[string]core.TaskState{}, workOrderStates: map[string]core.WorkOrderState{}}
}

// Violations returns the findings so far, in the order of the events.
func (f *LifecycleAuditFold) Violations() []LifecycleAuditViolation { return f.violations }

// Observe folds the next event. The caller supplies events by ascending
// (at, id) across all tasks: a corrupt history can hold one work order's
// events on two tasks, so a per-task order would audit it differently.
func (f *LifecycleAuditFold) Observe(event core.Event) {
	switch event.Kind {
	case "task.created":
		var task TaskCreatedEvent
		if json.Unmarshal(event.Payload, &task) == nil && task.State != "" {
			f.taskStates[event.TaskID] = task.State
		}
	case "task.state_changed":
		f.observeTaskChange(event)
	default:
		f.observeWorkOrder(event)
	}
}

func (f *LifecycleAuditFold) observeTaskChange(event core.Event) {
	current, known := f.taskStates[event.TaskID]
	found := LifecycleAuditViolation{Space: core.TaskLifecycle, Entity: event.TaskID, TaskID: event.TaskID, EventID: event.ID, PriorState: string(current)}
	report := func(from, command, reason string) {
		violation := found
		violation.From, violation.Command, violation.Reason = from, command, reason
		f.violations = append(f.violations, violation)
	}
	var payload struct {
		From    core.TaskState   `json:"from"`
		To      core.TaskState   `json:"to"`
		Command core.TaskCommand `json:"command"`
	}
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		found.RecordedFrom, found.RecordedCommand, found.To = readableStateChange(event.Payload)
		report("", "", "invalid state-change payload: "+err.Error())
		return
	}
	found.RecordedFrom, found.RecordedCommand, found.To = string(payload.From), string(payload.Command), string(payload.To)
	if known && current != payload.From {
		report(string(current), string(payload.Command), fmt.Sprintf("event records source %q, prior history resolves to %q", payload.From, current))
	}
	if payload.Command != "" {
		if !legacyTaskHistoryEdge(payload.From, payload.Command, payload.To) {
			to, err := core.TransitionTask(payload.From, payload.Command)
			if err != nil || to != payload.To {
				report(string(payload.From), string(payload.Command), transitionReason(err, string(to), string(payload.To)))
			}
		}
	} else if !taskEdgeExists(payload.From, payload.To) {
		report(string(payload.From), "<historical>", "edge is absent from the canonical table")
	}
	if payload.To != "" {
		f.taskStates[event.TaskID] = payload.To
	}
}

// readableStateChange returns each member of a damaged state change that holds
// a string by itself. One malformed member must not hide what the event
// recorded beside it, so the malformed and absent ones alone are empty.
func readableStateChange(payload json.RawMessage) (from, command, to string) {
	var members struct {
		From    json.RawMessage `json:"from"`
		To      json.RawMessage `json:"to"`
		Command json.RawMessage `json:"command"`
	}
	if json.Unmarshal(payload, &members) != nil {
		return "", "", ""
	}
	return readableString(members.From), readableString(members.Command), readableString(members.To)
}

func readableString(member json.RawMessage) string {
	var value string
	if json.Unmarshal(member, &value) != nil {
		return ""
	}
	return value
}

// readableWorkOrderChange returns what a work-order event recorded about its
// move, each member read by itself. Some kinds record a prior state and a
// command, and the others leave them empty. The audit judges the event by its
// kind and by workOrderStateFromEvent, so these values change no finding.
func readableWorkOrderChange(payload json.RawMessage) (from, command, to string) {
	var members struct {
		PriorState json.RawMessage `json:"prior_state"`
		Command    json.RawMessage `json:"command"`
		State      json.RawMessage `json:"state"`
		NewState   json.RawMessage `json:"new_state"`
	}
	if json.Unmarshal(payload, &members) != nil {
		return "", "", ""
	}
	if to = readableString(members.NewState); to == "" {
		to = readableString(members.State)
	}
	return readableString(members.PriorState), readableString(members.Command), to
}

func (f *LifecycleAuditFold) observeWorkOrder(event core.Event) {
	from := f.workOrderStates[event.JobID]
	command, relevant := workOrderEventCommand(event, from)
	if !relevant || event.JobID == "" {
		return
	}
	to := workOrderStateFromEvent(event)
	// From and Command carry what the audit judged, which is the prior history
	// and the event's kind. The recorded values come from the event alone.
	report := func(command, reason string) {
		recordedFrom, recordedCommand, recordedTo := readableWorkOrderChange(event.Payload)
		f.violations = append(f.violations, LifecycleAuditViolation{Space: core.WorkOrderLifecycle, Entity: event.JobID, TaskID: event.TaskID, EventID: event.ID,
			From: string(from), RecordedFrom: recordedFrom, PriorState: string(from), Command: command, RecordedCommand: recordedCommand, To: recordedTo, Reason: reason})
	}
	if command != "" {
		expected, err := core.TransitionWorkOrder(from, command)
		if err != nil || (to != "" && expected != to) {
			report(string(command), transitionReason(err, string(expected), string(to)))
		} else {
			to = expected
		}
	} else if to != "" && to != from && !workOrderEdgeExists(from, to) {
		report("<historical>", "edge is absent from the canonical table")
	}
	if to != "" {
		f.workOrderStates[event.JobID] = to
	}
}

// legacyTaskHistoryEdge preserves append-only events emitted before DEC-17
// retired the route-human command from the current lifecycle vocabulary.
func legacyTaskHistoryEdge(from core.TaskState, command core.TaskCommand, to core.TaskState) bool {
	return from == core.TaskRunning && command == core.TaskCommand("triage.route_human") && to == core.TaskAwaiting
}

func taskEdgeExists(from, to core.TaskState) bool {
	for _, edge := range core.TaskTransitionAlternatives(from) {
		if edge.To == string(to) {
			return true
		}
	}
	return false
}
func workOrderEdgeExists(from, to core.WorkOrderState) bool {
	for _, edge := range core.WorkOrderTransitionAlternatives(from) {
		if edge.To == string(to) {
			return true
		}
	}
	return false
}

// workOrderEventCommands is every work-order event kind the audit folds, with
// the command it applies. An empty command records a state without one.
var workOrderEventCommands = map[string]core.WorkOrderCommand{
	"work_order.created":       core.WorkOrderCmdCreate,
	"work_order.claimed":       core.WorkOrderCmdClaim,
	"work_order.lease_renewed": core.WorkOrderCmdRenew,
	"work_order.released":      core.WorkOrderCmdRelease,
	"work_order.child_failed":  core.WorkOrderCmdRelease,
	"work_order.stalled":       core.WorkOrderCmdRelease,
	"work_order.preempted":     core.WorkOrderCmdPreempt,
	"work_order.retired":       core.WorkOrderCmdPreempt,
	"work_order.expired":       core.WorkOrderCmdExpire,
	"work_order.timed_out":     core.WorkOrderCmdTimeout,
	"work_order.stale":         core.WorkOrderCmdMarkStale,
	"work_order.redispatched":  core.WorkOrderCmdRedispatch,
	"work_order.recovered":     core.WorkOrderCmdRecover,
	"work_order.cancelled":     core.WorkOrderCmdCancel,
	"work_order.updated":       "",
}

// LifecycleAuditEventKinds returns, sorted, every event kind the audit folds.
// A store selects these kinds alone, so a kind the audit ignores costs no
// read and a kind added to the audit reaches every store's selection.
func LifecycleAuditEventKinds() []string {
	kinds := []string{"task.created", "task.state_changed"}
	for kind := range workOrderEventCommands {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

func workOrderEventCommand(event core.Event, from core.WorkOrderState) (core.WorkOrderCommand, bool) {
	command, relevant := workOrderEventCommands[event.Kind]
	switch event.Kind {
	case "work_order.redispatched":
		// W14 is stale -> queued: the retired queue clock's redispatch, and
		// the clock's return of a stored stale order (component-work-orders
		// invariant 5). Historical queued recovery events were
		// state-preserving metadata resets, so they carry no lifecycle command
		// (component-task-lifecycle).
		if from == core.WorkOrderQueued {
			return "", true
		}
	case "work_order.recovered":
		// Historical queued recovery was a state-preserving metadata reset;
		// stale and timed-out recovery is W13.
		if from == core.WorkOrderQueued {
			return "", true
		}
		if from == core.WorkOrderClaimed || from == core.WorkOrderSubmitted {
			return core.WorkOrderCmdRedispatch, true
		}
	}
	return command, relevant
}

func workOrderStateFromEvent(event core.Event) core.WorkOrderState {
	var payload struct {
		State    core.WorkOrderState `json:"state"`
		NewState core.WorkOrderState `json:"new_state"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil {
		return ""
	}
	if payload.NewState != "" {
		return payload.NewState
	}
	if payload.State != "" {
		return payload.State
	}
	return ""
}

func transitionReason(err error, got, want string) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("command resolves to %q, event records %q", got, want)
}

// TaskGateObservation is one task row's persisted gate kind. The audit compares
// it with the latest task.state_changed command and writes nothing.
type TaskGateObservation struct {
	TaskID   string
	State    core.TaskState
	GateKind core.GateKind
}

// TaskGateAuditViolation is a report-only discrepancy between a task row and
// the command that last entered its current state. An empty expected kind is
// never valid for awaiting_human: an unmapped command stays empty on the row
// and is flagged here.
type TaskGateAuditViolation struct {
	TaskID   string `json:"task_id"`
	State    string `json:"state"`
	GateKind string `json:"gate_kind"`
	Command  string `json:"command"`
	Expected string `json:"expected"`
	Reason   string `json:"reason"`
}

// AuditTaskGateKinds reports awaiting rows whose latest command is missing or
// unmapped, rows whose stored kind disagrees with that command, and non-awaiting
// rows that still carry a kind. It does not amend history or projections.
func AuditTaskGateKinds(tasks []TaskGateObservation, events []core.Event) []TaskGateAuditViolation {
	latest := map[string]core.Event{}
	for _, event := range events {
		if event.Kind != "task.state_changed" || event.TaskID == "" {
			continue
		}
		prior, ok := latest[event.TaskID]
		if !ok || event.At.After(prior.At) || (event.At.Equal(prior.At) && event.ID > prior.ID) {
			latest[event.TaskID] = event
		}
	}
	var violations []TaskGateAuditViolation
	for _, task := range tasks {
		event, ok := latest[task.TaskID]
		command := taskStateCommand(event)
		expected := core.GateKind("")
		if ok {
			expected = core.GateKindFor(task.State, command)
		}
		switch {
		case task.State == core.TaskAwaiting && !ok:
			violations = append(violations, taskGateViolation(task, "", "", "no history"))
		case task.State == core.TaskAwaiting && expected == "":
			violations = append(violations, taskGateViolation(task, command, expected, "unmapped"))
		case task.GateKind != expected:
			reason := "mismatch"
			if task.State != core.TaskAwaiting {
				reason = "stale kind"
			}
			violations = append(violations, taskGateViolation(task, command, expected, reason))
		}
	}
	return violations
}

func taskStateCommand(event core.Event) core.TaskCommand {
	var payload struct {
		Command core.TaskCommand `json:"command"`
	}
	if json.Unmarshal(event.Payload, &payload) != nil {
		return ""
	}
	return payload.Command
}

func taskGateViolation(task TaskGateObservation, command core.TaskCommand, expected core.GateKind, reason string) TaskGateAuditViolation {
	return TaskGateAuditViolation{TaskID: task.TaskID, State: string(task.State), GateKind: string(task.GateKind), Command: string(command), Expected: string(expected), Reason: reason}
}
