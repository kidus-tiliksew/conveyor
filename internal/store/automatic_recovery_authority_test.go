package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

func answeredAuthorityOrder() core.WorkOrder {
	return core.WorkOrder{
		ID: "task-1-implement-1", TaskID: "task-1", Stage: core.StageImplement, State: core.WorkOrderQueued,
		LastAttemptOutcome: core.WorkOrderOutcomeReleased, LastFailureMessage: core.WorkOrderReleaseReasonOperatorCheckpointReached,
		RetrySuppressed: true, LastAttemptID: "attempt-1",
		Checkpoint: &core.WorkOrderCheckpoint{
			DecisionRequest: "Confirm req-a v3 and design-b v5, then recover.",
			Class:           core.WorkOrderCheckpointClassAuthorityConflict,
			Citations: []core.WorkOrderAuthorityConflictCitation{
				{DocumentID: "design-b", CitedVersion: 4, StatementOrSectionID: "Recovery"},
				{DocumentID: "req-a", CitedVersion: 2, StatementOrSectionID: "AC-1.1"},
				{DocumentID: "design-b", CitedVersion: 3, StatementOrSectionID: "Next action"},
			},
		},
	}
}

func answeredAuthority() CitedAuthority {
	return CitedAuthority{Documents: answeredAuthorityDocuments()}
}

// decisionAuthorityOrder cites DEC-1 twice and, when mixed, req-a between.
func decisionAuthorityOrder(mixed bool) core.WorkOrder {
	order := answeredAuthorityOrder()
	order.Checkpoint.Citations = []core.WorkOrderAuthorityConflictCitation{{DocumentID: "DEC-1"}, {DocumentID: "DEC-1", StatementOrSectionID: "2"}}
	if mixed {
		order.Checkpoint.Citations = []core.WorkOrderAuthorityConflictCitation{{DocumentID: "DEC-1"}, {DocumentID: "req-a", CitedVersion: 2}, {DocumentID: "DEC-1", StatementOrSectionID: "2"}}
	}
	return order
}

func authorityDecisions(decisions ...core.Decision) map[string]core.Decision {
	out := map[string]core.Decision{}
	for _, decision := range decisions {
		out[decision.ID] = decision
	}
	return out
}

func answeredAuthorityDocuments() map[string]AuthorityDocument {
	return map[string]AuthorityDocument{
		"req-a":    {ID: "req-a", Kind: "requirement", Found: true, CurrentVersion: 3},
		"design-b": {ID: "design-b", Kind: "system_design", Found: true, CurrentVersion: 5},
	}
}

// TestDecideAnsweredAuthorityRecovery reaches every AR-3a condition row
// (req-260820-394cac AC-2.6, AC-2.7; req-bounded-automatic-recovery AC-2.2).
func TestDecideAnsweredAuthorityRecovery(t *testing.T) {
	queued := core.Task{ID: "task-1", State: core.TaskQueued}
	cases := []struct {
		name      string
		task      core.TaskState
		order     func(*core.WorkOrder)
		documents func(map[string]AuthorityDocument)
		recover   bool
	}{
		{name: "every citation answered", recover: true},
		{name: "running task", task: core.TaskRunning, recover: true},
		{name: "awaiting human task", task: core.TaskAwaiting},
		{name: "parked task", task: core.TaskParked},
		{name: "approved task", task: core.TaskApproved},
		{name: "merged task", task: core.TaskMerged},
		{name: "closed task", task: core.TaskClosed},
		{name: "verify stage", order: func(o *core.WorkOrder) { o.Stage = core.StageVerify }},
		{name: "spec stage", order: func(o *core.WorkOrder) { o.Stage = core.StageSpec }},
		{name: "live claim", order: func(o *core.WorkOrder) { o.State = core.WorkOrderClaimed }},
		{name: "stale order", order: func(o *core.WorkOrder) { o.State = core.WorkOrderStale }},
		{name: "already recovered", order: func(o *core.WorkOrder) { o.LastAttemptOutcome = ""; o.RetrySuppressed = false }},
		{name: "expired outcome", order: func(o *core.WorkOrder) { o.LastAttemptOutcome = core.WorkOrderOutcomeExpired }},
		{name: "plan revision release", order: func(o *core.WorkOrder) { o.LastFailureMessage = "plan revision requested" }},
		{name: "retry not suppressed", order: func(o *core.WorkOrder) { o.RetrySuppressed = false }},
		{name: "suppression reason", order: func(o *core.WorkOrder) { o.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason }},
		{name: "no release attempt", order: func(o *core.WorkOrder) { o.LastAttemptID = "" }},
		{name: "no checkpoint", order: func(o *core.WorkOrder) { o.Checkpoint = nil }},
		{name: "no class", order: func(o *core.WorkOrder) { o.Checkpoint.Class = "" }},
		{name: "other class", order: func(o *core.WorkOrder) { o.Checkpoint.Class = "repository_reality" }},
		{name: "blank decision request", order: func(o *core.WorkOrder) { o.Checkpoint.DecisionRequest = "  " }},
		{name: "no citations", order: func(o *core.WorkOrder) { o.Checkpoint.Citations = nil }},
		{name: "verification checkpoint", order: func(o *core.WorkOrder) {
			o.Checkpoint.Verification = &core.WorkOrderVerificationCheckpoint{ContextID: "ctx"}
		}},
		{name: "recovery refusal", order: func(o *core.WorkOrder) { o.RecoveryRefusal = "superseded" }},
		{name: "partial confirmation", documents: func(d map[string]AuthorityDocument) {
			d["req-a"] = AuthorityDocument{ID: "req-a", Found: true, CurrentVersion: 2}
		}},
		{name: "dismissal leaves cited version current", documents: func(d map[string]AuthorityDocument) {
			d["design-b"] = AuthorityDocument{ID: "design-b", Found: true, CurrentVersion: 4}
		}},
		{name: "duplicate citation unanswered", order: func(o *core.WorkOrder) { o.Checkpoint.Citations[2].CitedVersion = 5 }},
		{name: "pending version on cited document", documents: func(d map[string]AuthorityDocument) {
			doc := d["design-b"]
			doc.PendingVersions = 1
			d["design-b"] = doc
		}},
		{name: "advanced before release with new pending version", documents: func(d map[string]AuthorityDocument) {
			d["req-a"] = AuthorityDocument{ID: "req-a", Found: true, CurrentVersion: 9, PendingVersions: 1}
		}},
		{name: "missing document", documents: func(d map[string]AuthorityDocument) { delete(d, "req-a") }},
		{name: "archived document", documents: func(d map[string]AuthorityDocument) {
			doc := d["req-a"]
			doc.Found = false
			d["req-a"] = doc
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := queued
			if tc.task != "" {
				task.State = tc.task
			}
			order := answeredAuthorityOrder()
			if tc.order != nil {
				tc.order(&order)
			}
			documents := answeredAuthorityDocuments()
			if tc.documents != nil {
				tc.documents(documents)
			}
			got := DecideAnsweredAuthorityRecovery(task, order, CitedAuthority{Documents: documents})
			if got.Recover != tc.recover {
				t.Fatalf("Recover = %v, want %v (%+v)", got.Recover, tc.recover, got)
			}
			if !tc.recover && (got.RequestID != "" || got.Direction != "" || got.Citations != nil) {
				t.Fatalf("refused decision carries an act: %+v", got)
			}
		})
	}
}

// A cited decision recovers the order only when its replacements end at a
// confirmed decision and nothing proposed names the cited decision itself. A
// document cited beside it keeps its own rule for every citation
// (component-work-orders rule 9; DEC-199).
func TestDecideAnsweredAuthorityRecoveryForDecisions(t *testing.T) {
	alone := core.Decision{ID: "DEC-1", Status: core.DecisionConfirmed}
	replaced := core.Decision{ID: "DEC-1", Status: core.DecisionSuperseded, SupersededBy: "DEC-2"}
	winner := core.Decision{ID: "DEC-2", Status: core.DecisionConfirmed, Supersedes: "DEC-1"}
	middle := core.Decision{ID: "DEC-2", Status: core.DecisionSuperseded, Supersedes: "DEC-1", SupersededBy: "DEC-3"}
	last := core.Decision{ID: "DEC-3", Status: core.DecisionConfirmed, Supersedes: "DEC-2"}
	proposal := func(id, supersedes string) core.Decision {
		return core.Decision{ID: id, Status: core.DecisionProposed, Supersedes: supersedes}
	}
	answered, unanswered := AuthorityDocument{ID: "req-a", Found: true, CurrentVersion: 3}, AuthorityDocument{ID: "req-a", Found: true, CurrentVersion: 2}
	pending := AuthorityDocument{ID: "req-a", Found: true, CurrentVersion: 3, PendingVersions: 1}
	for _, tc := range []struct {
		name      string
		decisions map[string]core.Decision
		successor string
	}{
		{name: "confirmed alone", decisions: authorityDecisions(alone)},
		{name: "unrelated decision confirmed", decisions: authorityDecisions(alone, core.Decision{ID: "DEC-7", Status: core.DecisionConfirmed})},
		{name: "one proposal", decisions: authorityDecisions(alone, proposal("DEC-2", "DEC-1"))},
		{name: "replaced", decisions: authorityDecisions(replaced, winner), successor: "DEC-2"},
		{name: "replaced with a proposal left", decisions: authorityDecisions(replaced, winner, proposal("DEC-4", "DEC-1"))},
		{name: "replaced twice", decisions: authorityDecisions(replaced, middle, last), successor: "DEC-3"},
		{name: "proposal against the replacement only", decisions: authorityDecisions(replaced, winner, proposal("DEC-4", "DEC-2")), successor: "DEC-2"},
		{name: "last proposal dismissed without a winner", decisions: authorityDecisions(alone, core.Decision{ID: "DEC-2", Status: core.DecisionDismissed, Supersedes: "DEC-1"})},
		{name: "missing decision", decisions: authorityDecisions()},
		{name: "missing replacement", decisions: authorityDecisions(replaced)},
	} {
		for _, mixed := range []struct {
			name      string
			documents map[string]AuthorityDocument
			answered  bool
		}{
			{name: "alone", answered: true},
			{name: "answered document", documents: map[string]AuthorityDocument{"req-a": answered}, answered: true},
			{name: "unanswered document", documents: map[string]AuthorityDocument{"req-a": unanswered}},
			{name: "document with a pending version", documents: map[string]AuthorityDocument{"req-a": pending}},
		} {
			t.Run(tc.name+"/"+mixed.name, func(t *testing.T) {
				order := decisionAuthorityOrder(mixed.documents != nil)
				got := DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, order, CitedAuthority{Documents: mixed.documents, Decisions: tc.decisions})
				if want := tc.successor != "" && mixed.answered; got.Recover != want {
					t.Fatalf("Recover = %v, want %v (%+v)", got.Recover, want, got)
				}
				if !got.Recover {
					if got.RequestID != "" || got.Direction != "" || got.Citations != nil {
						t.Fatalf("refused decision carries an act: %+v", got)
					}
					return
				}
				want := "Continue under the newly confirmed authority: DEC-1 by " + tc.successor + "."
				if mixed.documents != nil {
					want = "Continue under the newly confirmed authority: DEC-1 by " + tc.successor + ", req-a v3."
				}
				if got.Direction != want || len(got.Citations) != len(order.Checkpoint.Citations) {
					t.Fatalf("direction = %q citations = %+v, want %q", got.Direction, got.Citations, want)
				}
			})
		}
	}
	// Two citations of one document must both be answered, although the lower
	// one is, when a decision is cited beside them.
	order := decisionAuthorityOrder(true)
	order.Checkpoint.Citations = append(order.Checkpoint.Citations, core.WorkOrderAuthorityConflictCitation{DocumentID: "req-a", CitedVersion: 3})
	if got := DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, order, CitedAuthority{Documents: map[string]AuthorityDocument{"req-a": answered}, Decisions: authorityDecisions(replaced, winner)}); got.Recover {
		t.Fatalf("recovered past an unanswered citation: %+v", got)
	}
}

func TestAnsweredAuthorityDirectionAndRequestID(t *testing.T) {
	order := answeredAuthorityOrder()
	got := DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, order, answeredAuthority())
	if want := "Continue under the newly confirmed authority: design-b v5, req-a v3."; got.Direction != want {
		t.Fatalf("direction = %q, want %q", got.Direction, want)
	}
	if want := "authority-confirmed/task-1-implement-1/attempt-1"; got.RequestID != want {
		t.Fatalf("request ID = %q, want %q", got.RequestID, want)
	}
	want := []AnsweredAuthorityCitation{
		{DocumentID: "design-b", CitedVersion: 4, ConfirmedVersion: 5}, {DocumentID: "req-a", CitedVersion: 2, ConfirmedVersion: 3},
		{DocumentID: "design-b", CitedVersion: 3, ConfirmedVersion: 5},
	}
	if len(got.Citations) != len(want) {
		t.Fatalf("citations = %+v", got.Citations)
	}
	for i := range want {
		if got.Citations[i] != want[i] {
			t.Fatalf("citation %d = %+v, want %+v", i, got.Citations[i], want[i])
		}
	}
	order.LastAttemptID = "attempt-2"
	if next := DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, order, answeredAuthority()); next.RequestID == got.RequestID {
		t.Fatalf("a later release reused request ID %q", next.RequestID)
	}
	if ids := AnsweredAuthorityDocumentIDs(order); len(ids) != 2 || ids[0] != "design-b" || ids[1] != "req-a" {
		t.Fatalf("document IDs = %v", ids)
	}
}

// TestAnsweredAuthorityIsOutsideMechanicalDecision keeps the AR-3 table's
// checkpoint row: the mechanical decision never acts on a checkpoint order.
func TestAnsweredAuthorityIsOutsideMechanicalDecision(t *testing.T) {
	now := time.Date(2026, 10, 15, 14, 0, 0, 0, time.UTC)
	for _, bound := range []int{0, 2} {
		policy := config.DefaultRecoveryPolicy()
		policy.AutomaticRecoveries = bound
		if got := DecideAutomaticRecovery(policy, core.Task{State: core.TaskQueued}, answeredAuthorityOrder(), now); got.Kind != AutomaticRecoveryNone {
			t.Fatalf("bound %d: mechanical decision = %+v", bound, got)
		}
	}
}

func TestAuthorityConfirmedEventPayloadAndReleaseAttempt(t *testing.T) {
	order := answeredAuthorityOrder()
	decision := DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, order, answeredAuthority())
	payload := AuthorityConfirmedEventPayload("ws", order, decision, 42)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"reason": "authority_confirmed", "automatic": true, "command": "", "release_attempt_id": "attempt-1", "release_event_id": float64(42), "prior_state": "queued", "new_state": "queued", "prior_outcome": "released"} {
		if decoded[key] != want {
			t.Fatalf("payload %s = %#v, want %#v", key, decoded[key], want)
		}
	}
	if _, ok := decoded["recovery_number"]; ok {
		t.Fatalf("payload names a ledger recovery number: %s", raw)
	}
	// Each citation keeps its own entry in order: a document with its two
	// versions, a decision with its replacement and no version.
	mixed := decisionAuthorityOrder(true)
	for name, tc := range map[string]struct {
		order     core.WorkOrder
		authority CitedAuthority
		want      string
	}{
		"documents": {order, answeredAuthority(), `[{"document_id":"design-b","cited_version":4,"confirmed_version":5},{"document_id":"req-a","cited_version":2,"confirmed_version":3},{"document_id":"design-b","cited_version":3,"confirmed_version":5}]`},
		"decisions": {mixed, CitedAuthority{Documents: answeredAuthorityDocuments(), Decisions: authorityDecisions(
			core.Decision{ID: "DEC-1", Status: core.DecisionSuperseded, SupersededBy: "DEC-2"}, core.Decision{ID: "DEC-2", Status: core.DecisionConfirmed, Supersedes: "DEC-1"},
		)}, `[{"document_id":"DEC-1","document_kind":"decision","confirmed_successor_id":"DEC-2"},{"document_id":"req-a","cited_version":2,"confirmed_version":3},{"document_id":"DEC-1","document_kind":"decision","confirmed_successor_id":"DEC-2"}]`},
	} {
		event := core.JSONPayload(AuthorityConfirmedEventPayload("ws", tc.order, DecideAnsweredAuthorityRecovery(core.Task{State: core.TaskQueued}, tc.order, tc.authority), 42))
		var nested struct {
			Citations json.RawMessage `json:"citations"`
		}
		if err = json.Unmarshal(event, &nested); err != nil || string(nested.Citations) != tc.want {
			t.Fatalf("%s citations = %s (%v), want %s", name, nested.Citations, err, tc.want)
		}
	}
	if got := ReleaseEventAttemptID(core.Event{Payload: core.JSONPayload(map[string]any{"attempt_id": "attempt-1"})}); got != "attempt-1" {
		t.Fatalf("release attempt = %q", got)
	}
}

// No command can record a cycle, so it is written into the volatile store
// directly. The read ends, and only the cyclic citation has no answer
// (DEC-199).
func TestCitedDecisionsCycleInMemory(t *testing.T) {
	m := NewMemory().(*memory)
	ctx := WithWorkspace(t.Context(), "ws")
	for _, decision := range []core.Decision{
		{ID: "DEC-1", Status: core.DecisionSuperseded, Supersedes: "DEC-2", SupersededBy: "DEC-2"},
		{ID: "DEC-2", Status: core.DecisionSuperseded, Supersedes: "DEC-1", SupersededBy: "DEC-1"},
		{ID: "DEC-3", Status: core.DecisionSuperseded, SupersededBy: "DEC-4"},
		{ID: "DEC-4", Status: core.DecisionConfirmed, Supersedes: "DEC-3"},
	} {
		m.decisions[memoryScopedKey{workspace: "ws", id: decision.ID}] = decision
	}
	decisions, err := m.ListCitedDecisions(ctx, []string{"DEC-1", "DEC-3"})
	if err != nil || len(decisions) != 4 {
		t.Fatalf("read = %+v, %v", decisions, err)
	}
	got := nextaction.ResolveCitedAuthority([]core.WorkOrderAuthorityConflictCitation{{DocumentID: "DEC-1"}, {DocumentID: "DEC-3"}}, nextaction.CitedAuthorityFacts{Decisions: decisions})
	if got.Answered || got.Direction != "" || got.Citations[0].Successor != "" || got.Citations[1].Successor != "DEC-4" {
		t.Fatalf("answer = %+v, want only DEC-3 answered", got)
	}
}
