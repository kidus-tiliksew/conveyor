package store

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestAuditLifecycleHistoryReportsOnlyEdgesOutsideCanonicalTables(t *testing.T) {
	now := time.Now().UTC()
	events := []core.Event{
		{ID: 1, TaskID: "legal", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"from": core.TaskClaiming, "to": core.TaskQueued})},
		{ID: 2, TaskID: "legal", Kind: "task.state_changed", At: now.Add(time.Second), Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": core.TaskRunning, "command": core.TaskDispatchStart})},
		{ID: 3, TaskID: "illegal", Kind: "task.state_changed", At: now.Add(2 * time.Second), Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": core.TaskApproved})},
		{ID: 4, TaskID: "orders", JobID: "order-1", Kind: "work_order.created", At: now, Payload: core.JSONPayload(core.WorkOrder{ID: "order-1", State: core.WorkOrderQueued})},
		{ID: 5, TaskID: "orders", JobID: "order-1", Kind: "work_order.updated", At: now.Add(time.Second), Payload: core.JSONPayload(core.WorkOrder{ID: "order-1", State: core.WorkOrderCompleted})},
	}
	violations := AuditLifecycleHistory(events)
	if len(violations) != 2 {
		t.Fatalf("violations = %#v", violations)
	}
	byEntity := map[string]LifecycleAuditViolation{}
	for _, violation := range violations {
		byEntity[violation.Entity] = violation
	}
	if byEntity["illegal"].EventID != 3 {
		t.Fatalf("task violation = %#v", byEntity["illegal"])
	}
	if byEntity["order-1"].EventID != 5 {
		t.Fatalf("order violation = %#v", byEntity["order-1"])
	}
	if events[2].ID != 3 || events[4].ID != 5 {
		t.Fatal("audit modified source history")
	}
}

func TestAuditLifecycleHistoryAcceptsCommandedCancellation(t *testing.T) {
	events := []core.Event{{ID: 1, TaskID: "cancel", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClosed, "command": core.TaskCancel})}}
	if violations := AuditLifecycleHistory(events); len(violations) != 0 {
		t.Fatalf("violations = %#v", violations)
	}
}

// TestAuditLifecycleHistoryAcceptsBothReviewAcceptanceForms pins DEC-64(8) R2:
// the single review.accept edge and the historical gate.merge +
// intervention.approve_review pair both audit clean, with no backfill.
func TestAuditLifecycleHistoryAcceptsBothReviewAcceptanceForms(t *testing.T) {
	change := func(id int64, task string, from, to core.TaskState, command core.TaskCommand) core.Event {
		return core.Event{ID: id, TaskID: task, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": from, "to": to, "command": command})}
	}
	events := []core.Event{
		change(1, "accepted", core.TaskRunning, core.TaskApproved, core.TaskReviewAccept),
		change(2, "historical", core.TaskRunning, core.TaskAwaiting, core.TaskGateMerge),
		change(3, "historical", core.TaskAwaiting, core.TaskApproved, core.TaskInterventionApproveReview),
	}
	if violations := AuditLifecycleHistory(events); len(violations) != 0 {
		t.Fatalf("violations = %#v", violations)
	}
	if violations := AuditLifecycleHistory([]core.Event{change(4, "bad", core.TaskAwaiting, core.TaskApproved, core.TaskReviewAccept)}); len(violations) != 1 {
		t.Fatalf("review.accept from awaiting_human audited clean: %#v", violations)
	}
}

func TestAuditLifecycleHistoryAcceptsRetiredTriageRouteHumanEvent(t *testing.T) {
	events := []core.Event{{ID: 1, TaskID: "legacy-route-human", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{
		"from": core.TaskRunning, "to": core.TaskAwaiting, "command": "triage.route_human",
	})}}
	if violations := AuditLifecycleHistory(events); len(violations) != 0 {
		t.Fatalf("historical route-human event is no longer auditable: %#v", violations)
	}
}

func TestAuditLifecycleHistoryDetectsDisconnectedTaskEdges(t *testing.T) {
	events := []core.Event{
		{ID: 1, TaskID: "task", Kind: "task.created", Payload: core.JSONPayload(core.Task{ID: "task", State: core.TaskQueued})},
		{ID: 2, TaskID: "task", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": core.TaskRunning, "command": core.TaskDispatchStart})},
		{ID: 3, TaskID: "task", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskClaiming, "to": core.TaskQueued, "command": core.TaskIntakeFinalize})},
	}
	violations := AuditLifecycleHistory(events)
	if len(violations) != 1 || violations[0].EventID != 3 || violations[0].Reason == "" {
		t.Fatalf("violations = %#v", violations)
	}
}

func TestAuditLifecycleHistoryClassifiesHistoricalQueuedRecoveryAsRedispatch(t *testing.T) {
	events := []core.Event{
		{ID: 1, TaskID: "task", JobID: "order", Kind: "work_order.created", Payload: core.JSONPayload(core.WorkOrder{ID: "order", State: core.WorkOrderQueued})},
		{ID: 2, TaskID: "task", JobID: "order", Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{ID: "order", State: core.WorkOrderClaimed})},
		{ID: 3, TaskID: "task", JobID: "order", Kind: "work_order.child_failed", Payload: core.JSONPayload(map[string]any{"outcome": core.WorkOrderOutcomeChildFailure})},
		{ID: 4, TaskID: "task", JobID: "order", Kind: "work_order.recovered", Payload: core.JSONPayload(map[string]any{"prior_state": core.WorkOrderQueued, "new_state": core.WorkOrderQueued})},
	}
	if violations := AuditLifecycleHistory(events); len(violations) != 0 {
		t.Fatalf("violations = %#v", violations)
	}
}

func TestAuditTaskGateKindsReportsOnlyDiscrepancies(t *testing.T) {
	now := time.Now().UTC()
	events := []core.Event{
		{ID: 1, TaskID: "mapped", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"command": core.TaskDispatchStart})},
		{ID: 2, TaskID: "mapped", Kind: "task.state_changed", At: now.Add(time.Second), Payload: core.JSONPayload(map[string]any{"command": core.TaskCancel})},
		{ID: 9, TaskID: "mapped", Kind: "task.state_changed", At: now.Add(time.Second), Payload: core.JSONPayload(map[string]any{"command": core.TaskGateSpec})},
		{ID: 3, TaskID: "other", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"command": core.TaskJobFail})},
		{ID: 4, TaskID: "unmapped", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"command": core.TaskCancel})},
		{ID: 5, TaskID: "mismatch", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"command": core.TaskGateMerge})},
		{ID: 6, TaskID: "stale", Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"command": core.TaskOrderClaim})},
	}
	tasks := []TaskGateObservation{
		{TaskID: "mapped", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval},
		{TaskID: "other", State: core.TaskAwaiting, GateKind: core.GateKindJobFailure},
		{TaskID: "unmapped", State: core.TaskAwaiting},
		{TaskID: "missing", State: core.TaskAwaiting},
		{TaskID: "mismatch", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval},
		{TaskID: "stale", State: core.TaskRunning, GateKind: core.GateKindPlanApproval},
		{TaskID: "clear", State: core.TaskRunning},
	}
	violations := AuditTaskGateKinds(tasks, events)
	got := map[string]string{}
	for _, violation := range violations {
		got[violation.TaskID] = violation.Reason
	}
	want := map[string]string{"unmapped": "unmapped", "missing": "no history", "mismatch": "mismatch", "stale": "stale kind"}
	if len(got) != len(want) {
		t.Fatalf("violations = %#v", violations)
	}
	for id, reason := range want {
		if got[id] != reason {
			t.Fatalf("%s reason=%q, want %q (%#v)", id, got[id], reason, violations)
		}
	}
	if events[2].ID != 9 {
		t.Fatal("audit modified source history")
	}
}

// TestLifecycleCorrectionFoldParity: the slice audit sorts any input by time
// and then event ID, and the one-event-at-a-time audit of the selected kinds
// finds the same faults in the same order. The history interleaves two tasks,
// ties on time, holds IDs that fall as time advances, and puts one order's
// events on both tasks.
func TestLifecycleCorrectionFoldParity(t *testing.T) {
	at := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	event := func(id int64, offset int, task, job, kind, payload string) core.Event {
		return core.Event{ID: id, TaskID: task, JobID: job, Kind: kind, At: at.Add(time.Duration(offset) * time.Second), Payload: json.RawMessage(payload)}
	}
	ordered := []core.Event{
		event(90, 0, "a", "", "task.created", `{"state":"queued"}`),
		event(80, 1, "a", "", "task.state_changed", `{"from":"queued","to":"running","command":"dispatch.start"}`),
		event(81, 1, "a", "", "task.state_changed", `{"from":"running","to":"queued","command":"stage.advance"}`),
		event(70, 2, "b", "", "task.state_changed", `{"from":"queued","to":"claiming"}`),
		event(60, 3, "a", "job", "work_order.created", `{"state":"queued"}`),
		event(59, 4, "b", "job", "work_order.claimed", `{}`),
		event(58, 5, "a", "", "task.note", `{"from":"queued","to":"claiming"}`),
		event(57, 6, "a", "job", "work_order.lease_renewed", `{}`),
		event(56, 7, "b", "job", "work_order.updated", `{"state":"queued","new_state":"timed_out"}`),
		event(55, 8, "a", "job", "work_order.lease_renewed", `{"state":"claimed"}`),
		event(54, 9, "a", "", "task.state_changed", `{"from":7}`),
	}
	shuffled := slices.Clone(ordered)
	slices.SortFunc(shuffled, func(a, b core.Event) int { return int(a.ID - b.ID) })
	got := AuditLifecycleHistory(shuffled)

	type finding struct {
		event                          int64
		task, recorded, prior, command string
	}
	var found []finding
	for _, violation := range got {
		found = append(found, finding{violation.EventID, violation.TaskID, violation.RecordedFrom, violation.PriorState, violation.RecordedCommand})
	}
	want := []finding{{70, "b", "queued", "", ""}, {55, "a", "", "timed_out", ""}, {54, "a", "", "queued", ""}}
	if !reflect.DeepEqual(found, want) {
		t.Fatalf("findings=%+v, want %+v", found, want)
	}
	kinds := LifecycleAuditEventKinds()
	if !slices.IsSorted(kinds) || slices.Contains(kinds, "task.note") || slices.Contains(kinds, TaskHistoryCorrected) {
		t.Fatalf("audited kinds=%v, want sorted lifecycle kinds alone", kinds)
	}
	fold := NewLifecycleAuditFold()
	for _, item := range ordered {
		if slices.Contains(kinds, item.Kind) {
			fold.Observe(item)
		}
	}
	if !reflect.DeepEqual(fold.Violations(), got) {
		t.Fatalf("cursor audit=%+v, want the slice audit %+v", fold.Violations(), got)
	}
}

// TestLifecycleCorrectionReasons: a reason is part of a correction's key, so
// its text is exact, the same on every run, and free of credentials.
func TestLifecycleCorrectionReasons(t *testing.T) {
	secret := "ghp_" + strings.Repeat("aB3", 12)
	events := []core.Event{
		{ID: 1, TaskID: "refused", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskParked, "to": core.TaskRunning, "command": core.TaskDispatchStart})},
		{ID: 2, TaskID: "unreadable", Kind: "task.state_changed", Payload: json.RawMessage(`{"from":7,"to":"queued"}`)},
		{ID: 3, TaskID: "secret", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": secret})},
	}
	pending := PendingLifecycleCorrections(AuditLifecycleHistory(events), nil)
	if len(pending) != 3 {
		t.Fatalf("pending=%+v, want three", pending)
	}
	const refused = `invalid task transition from "parked" with command "dispatch.start" (allowed: task.cancel->closed, task.recover->queued, task.start_over->closed)`
	if got := pending[0].Correction.Reason; got != refused {
		t.Fatalf("refusal reason=%q, want %q", got, refused)
	}
	if got := pending[1].Correction; !strings.HasPrefix(got.Reason, "invalid state-change payload: json: cannot unmarshal number") || got.From != "" || got.To != string(core.TaskQueued) {
		t.Fatalf("unreadable payload correction=%+v", got)
	}
	if payload := string(pending[2].Event().Payload); strings.Contains(payload, secret) || pending[2].Correction.To == "" {
		t.Fatalf("correction payload=%s, want a redacted target", payload)
	}
	recorded := map[LifecycleCorrectionKey]bool{}
	for _, item := range pending {
		key, err := DecodeLifecycleCorrectionKey(item.Event().Payload)
		if err != nil {
			t.Fatal(err)
		}
		recorded[key] = true
	}
	for range 50 {
		if again := PendingLifecycleCorrections(AuditLifecycleHistory(events), recorded); len(again) != 0 {
			t.Fatalf("a repeated audit worded a reason differently: %+v", again)
		}
	}
	delete(recorded, LifecycleCorrectionKey{EventID: 1, Reason: refused})
	recorded[LifecycleCorrectionKey{EventID: 1, Reason: "an earlier wording"}] = true
	if again := PendingLifecycleCorrections(AuditLifecycleHistory(events), recorded); len(again) != 1 || again[0].Correction.Reason != refused {
		t.Fatalf("pending after a changed wording=%+v, want the present wording once", again)
	}
	for _, malformed := range []string{`{"corrected_event_id":1.5,"reason":"x"}`, `{"corrected_event_id":0,"reason":"x"}`, `{"corrected_event_id":1}`, `[]`} {
		if key, err := DecodeLifecycleCorrectionKey(json.RawMessage(malformed)); err == nil {
			t.Fatalf("malformed correction %s decoded as %+v", malformed, key)
		}
	}
}

// TestLifecycleCorrectionInterleaving: corrections, even with misleading
// members, and unknown kinds between lifecycle events change no finding.
func TestLifecycleCorrectionInterleaving(t *testing.T) {
	at := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	history := []core.Event{
		{ID: 1, TaskID: "task", Kind: "task.created", At: at, Payload: core.JSONPayload(map[string]any{"state": core.TaskQueued})},
		{ID: 2, TaskID: "task", Kind: "task.state_changed", At: at.Add(time.Minute), Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": core.TaskRunning, "command": core.TaskDispatchStart})},
		{ID: 3, TaskID: "task", Kind: "task.state_changed", At: at.Add(2 * time.Minute), Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClaiming})},
		{ID: 4, TaskID: "task", JobID: "order", Kind: "work_order.created", At: at.Add(3 * time.Minute), Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})},
		{ID: 5, TaskID: "task", JobID: "order", Kind: "work_order.updated", At: at.Add(4 * time.Minute), Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderCompleted})},
	}
	want := AuditLifecycleHistory(history)
	if len(want) != 2 {
		t.Fatalf("violations=%+v, want the two bad edges", want)
	}
	mixed := slices.Clone(history)
	for i, event := range history {
		for j, kind := range []string{TaskHistoryCorrected, "work_order.not_a_known_kind"} {
			mixed = append(mixed, core.Event{ID: int64(100 + 10*i + j), TaskID: "task", JobID: "order", Kind: kind, At: event.At.Add(time.Second),
				Payload: core.JSONPayload(map[string]any{"from": core.TaskParked, "to": core.TaskMerged, "command": core.TaskCancel, "state": core.WorkOrderCancelled})})
		}
	}
	if got := AuditLifecycleHistory(mixed); !reflect.DeepEqual(got, want) {
		t.Fatalf("violations with corrections=%+v, want %+v", got, want)
	}
}

// TestLifecycleCorrectionReadableMembers: a damaged event keeps every value it
// holds in readable form, the malformed and absent ones alone are empty, and
// the finding, its reason and the history after it stay as they were.
func TestLifecycleCorrectionReadableMembers(t *testing.T) {
	const badFrom = "invalid state-change payload: json: cannot unmarshal number into Go struct field .from of type core.TaskState"
	for _, c := range []struct {
		name, kind, payload       string
		from, command, to, reason string
	}{
		{"source", "task.state_changed", `{"from":7,"to":"running","command":"dispatch.start"}`, "", "dispatch.start", "running", badFrom},
		{"command", "task.state_changed", `{"from":"queued","to":"running","command":9}`, "queued", "", "running", "invalid state-change payload: json: cannot unmarshal number into Go struct field .command of type core.TaskCommand"},
		{"target", "task.state_changed", `{"from":"queued","to":["running"],"command":"dispatch.start"}`, "queued", "dispatch.start", "", "invalid state-change payload: json: cannot unmarshal array into Go struct field .to of type core.TaskState"},
		{"absent beside malformed", "task.state_changed", `{"from":7}`, "", "", "", badFrom},
		{"null beside malformed", "task.state_changed", `{"from":7,"to":null,"command":"dispatch.start"}`, "", "dispatch.start", "", badFrom},
		{"no object", "task.state_changed", `["queued","running"]`, "", "", "", "invalid state-change payload: json: cannot unmarshal array into Go value of type struct { From core.TaskState \"json:\\\"from\\\"\"; To core.TaskState \"json:\\\"to\\\"\"; Command core.TaskCommand \"json:\\\"command\\\"\" }"},
		{"order without recorded source", "work_order.updated", `{"state":"completed"}`, "", "", "completed", "edge is absent from the canonical table"},
		{"order with recorded source", "work_order.recovered", `{"prior_state":"stale","command":"recover","new_state":"queued"}`, "stale", "recover", "queued", `invalid work_order transition from "" with command "order.recover" (allowed: order.create->queued)`},
		{"order with malformed state", "work_order.recovered", `{"prior_state":4,"command":"recover","state":"queued","new_state":5}`, "", "recover", "queued", `invalid work_order transition from "" with command "order.recover" (allowed: order.create->queued)`},
		{"order without object", "work_order.recovered", `["queued"]`, "", "", "", `invalid work_order transition from "" with command "order.recover" (allowed: order.create->queued)`},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
			violations := AuditLifecycleHistory([]core.Event{
				{ID: 1, TaskID: "task", Kind: "task.created", At: at, Payload: json.RawMessage(`{"state":"queued"}`)},
				{ID: 2, TaskID: "task", JobID: "order", Kind: c.kind, At: at.Add(time.Second), Payload: json.RawMessage(c.payload)},
				// Valid only while the damaged event left the task queued.
				{ID: 3, TaskID: "task", Kind: "task.state_changed", At: at.Add(2 * time.Second), Payload: json.RawMessage(`{"from":"queued","to":"running","command":"dispatch.start"}`)},
			})
			pending := PendingLifecycleCorrections(violations, nil)
			if len(pending) != 1 {
				t.Fatalf("corrections=%+v, want one for the damaged event", pending)
			}
			got := pending[0].Correction
			if got.CorrectedEventID != 2 || got.From != c.from || got.Command != c.command || got.To != c.to || got.Reason != c.reason {
				t.Fatalf("correction=%+v, want from=%q command=%q to=%q reason=%q", got, c.from, c.command, c.to, c.reason)
			}
		})
	}
}

// TestLifecycleCorrectionIdentifiers: an identifier of a corrupt event can hold
// a credential. The payload and the text for people lose it, and the event
// still goes to its real task.
func TestLifecycleCorrectionIdentifiers(t *testing.T) {
	secret := "ghp_" + strings.Repeat("aB3", 12)
	violations := AuditLifecycleHistory([]core.Event{
		{ID: 1, TaskID: secret, JobID: secret, Kind: "work_order.updated", Payload: json.RawMessage(`{"state":"completed"}`)},
	})
	pending := PendingLifecycleCorrections(violations, nil)
	if len(pending) != 1 || pending[0].Event().TaskID != secret {
		t.Fatalf("pending=%d corrections, want one on the original task", len(pending))
	}
	if payload := string(pending[0].Event().Payload); strings.Contains(payload, secret) || pending[0].Correction.Entity == "" {
		t.Fatal("the correction payload holds the raw identifier or no entity")
	}
	scrubbed := ScrubLifecycleViolations(violations)[0]
	if scrubbed.TaskID == secret || scrubbed.Entity == secret || violations[0].TaskID != secret {
		t.Fatal("the text for people holds a raw identifier, or scrubbing changed the finding")
	}
}
