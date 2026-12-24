package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// PlanActAtomicRecord is one stored record of the volatile backend, for the
// shared suite, which this package's tests cannot import.
type PlanActAtomicRecord struct{ Table, Key, Record string }

// planActAtomicDump renders a value with every field, unexported and unserialized
// ones included, and follows pointers, so two dumps are equal only when the
// whole values are.
func planActAtomicDump(out *strings.Builder, value reflect.Value) {
	if value.IsValid() && value.Type() == reflect.TypeFor[time.Time]() {
		// The wall and monotonic readings. The location is a shared pointer.
		fmt.Fprintf(out, "time(%d,%d)", value.Field(0).Uint(), value.Field(1).Int())
		return
	}
	switch value.Kind() {
	case reflect.Invalid:
		out.WriteString("nil")
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			out.WriteString("nil")
			return
		}
		out.WriteString("&")
		planActAtomicDump(out, value.Elem())
	case reflect.Struct:
		out.WriteString("{")
		for i := range value.NumField() {
			out.WriteString(value.Type().Field(i).Name + ":")
			planActAtomicDump(out, value.Field(i))
			out.WriteString(" ")
		}
		out.WriteString("}")
	case reflect.Slice:
		if value.IsNil() {
			out.WriteString("nil")
			return
		}
		if value.Type().Elem().Kind() == reflect.Uint8 {
			fmt.Fprintf(out, "bytes(%s)", value.Bytes())
			return
		}
		out.WriteString("[")
		for i := range value.Len() {
			planActAtomicDump(out, value.Index(i))
			out.WriteString(" ")
		}
		out.WriteString("]")
	case reflect.Map:
		if value.IsNil() {
			out.WriteString("nil")
			return
		}
		var entries []string
		for _, key := range value.MapKeys() {
			var entry strings.Builder
			planActAtomicDump(&entry, key)
			entry.WriteString("=>")
			planActAtomicDump(&entry, value.MapIndex(key))
			entries = append(entries, entry.String())
		}
		slices.Sort(entries)
		out.WriteString("map[" + strings.Join(entries, " ") + "]")
	case reflect.String:
		fmt.Fprintf(out, "%q", value.String())
	default:
		fmt.Fprintf(out, "%v", value)
	}
}

func planActAtomicText(value any) string {
	var out strings.Builder
	planActAtomicDump(&out, reflect.ValueOf(value))
	return out.String()
}

// PlanActAtomicRowsForTest reads every record of one task. An empty task ID
// reads the records that belong to no task: the lineage graph, the event
// counter, and the workspace events.
func PlanActAtomicRowsForTest(st Backend, taskID string) []PlanActAtomicRecord {
	m := st.(*volatileMemory).memory
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.planActAtomicRowsLocked(taskID)
}

func (m *memory) planActAtomicRowsLocked(taskID string) []PlanActAtomicRecord {
	var rows []PlanActAtomicRecord
	add := func(table, key string, value any) {
		rows = append(rows, PlanActAtomicRecord{Table: table, Key: key, Record: planActAtomicText(value)})
	}
	if taskID == "" {
		for _, key := range slices.Sorted(maps.Keys(m.lineage.links)) {
			add("links", key, m.lineage.links[key])
		}
		add("links_by_node", "", m.lineage.byNode)
		add("event_counter", "", m.nextEventID)
		for _, event := range m.events[""] {
			add("workspace_events", fmt.Sprint(event.ID), event)
		}
		return rows
	}
	add("tasks", taskID, m.tasks[taskID])
	for _, spec := range m.specs[taskID] {
		add("task_specs", fmt.Sprint(spec.Version), spec)
	}
	orders := m.taskOrdersLocked(taskID)
	slices.SortFunc(orders, func(a, b core.WorkOrder) int { return cmp.Compare(a.ID, b.ID) })
	for _, order := range orders {
		add("work_orders", order.ID, order)
	}
	for _, event := range m.events[taskID] {
		add("events", fmt.Sprint(event.ID), event)
	}
	for _, job := range m.jobs[taskID] {
		add("jobs", job.ID, job)
	}
	for _, key := range slices.Sorted(maps.Keys(m.riskOrders)) {
		if m.riskOrders[key].taskID == taskID {
			add("risk_orders", key, m.riskOrders[key])
		}
	}
	for key, ratings := range m.riskRatings {
		if key.id == taskID {
			add("task_risk_ratings", key.workspace, ratings)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(m.setupChanges)) {
		change := m.setupChanges[key]
		if change.Request.TaskID == taskID || change.Attach != nil && change.Attach.Task.ID == taskID {
			add("task_setup_changes", key, change)
		}
	}
	add("task_activity", taskID, m.taskActivity[taskID])
	return rows
}

// ErrPlanActAtomicForTest is the error that an armed fault returns.
var ErrPlanActAtomicForTest = errors.New("injected plan act fault")

// PlanActAtomicFaultForTest returns a context under which one plan act on
// taskID fails: after its first cancelled order, or, with lifecycle set, after
// the plan-state move of its lifecycle command. ran reports how often the
// fault fired and what it found wrong in the rows that the act had changed.
func PlanActAtomicFaultForTest(ctx context.Context, taskID string, lifecycle bool, selected []string, to core.PlanState) (armed context.Context, ran func() (int, string)) {
	runs, problem := 0, ""
	want := planActAtomicOrderCancelled
	if lifecycle {
		want = planActAtomicPlanMoved
	}
	hook := planActAtomicHook(func(staged *memory, step planActAtomicStep, _ string) error {
		if step != want {
			return nil
		}
		runs++
		var cancelled []string
		for _, id := range selected {
			if staged.workOrders[id].State == core.WorkOrderCancelled {
				cancelled = append(cancelled, id)
			}
		}
		moved := staged.tasks[taskID].PlanState == to
		if lifecycle && (!slices.Equal(cancelled, selected) || !moved) || !lifecycle && (!slices.Equal(cancelled, selected[:1]) || moved) {
			problem = fmt.Sprintf("the fault read the cancelled orders %v and moved=%t", cancelled, moved)
		}
		return ErrPlanActAtomicForTest
	})
	return context.WithValue(ctx, planActAtomicHookKey{}, hook), func() (int, string) { return runs, problem }
}

// SeedPlanActAtomicReplayForTest stores one replay record of a policy change
// or of an attach, whichever is set.
func SeedPlanActAtomicReplayForTest(st Backend, workspace string, policy *SetupChangeRequest, policyResult SetupChangeResult, attach *AttachPlanRequest, attachResult AttachPlanResult) {
	m := st.(*volatileMemory).memory
	m.mu.Lock()
	defer m.mu.Unlock()
	if attach != nil {
		m.setupChanges[attach.RequestID] = memorySetupChange{Workspace: workspace, Identity: core.JSONPayload(AttachPlanIdentity(*attach)), Attach: &attachResult}
		return
	}
	m.setupChanges[policy.RequestID] = memorySetupChange{Workspace: workspace, Request: *policy, Result: policyResult}
}

// requirePlanActAtomicRows fails unless two reads of the store are equal.
func requirePlanActAtomicRows(t *testing.T, what string, before, after []PlanActAtomicRecord) {
	t.Helper()
	for i := range min(len(before), len(after)) {
		if before[i] != after[i] {
			t.Fatalf("%s changed %s %s:\nbefore %s\nafter  %s", what, after[i].Table, after[i].Key, before[i].Record, after[i].Record)
		}
	}
	if len(before) != len(after) {
		t.Fatalf("%s left %d records, want %d", what, len(after), len(before))
	}
}
