package nextaction

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The agent question presents an authority_conflict checkpoint with its
// cited pending proposals and per-proposal decisions before the answer
// (req-operator-next-action AC-1.4, AC-1.6, AC-1.8; req-260820-394cac AC-2.3,
// AC-2.5, AC-3.2; feature-operator-next-action NA-3, NA-4).
func TestAgentQuestionAuthorityConflictPresentation(t *testing.T) {
	now := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: "component-http-api", CitedVersion: 43, StatementOrSectionID: "Live task event stream"},
		{DocumentID: "component-http-api", CitedVersion: 43, StatementOrSectionID: "Route index"},
		{DocumentID: "req-checkpoints", CitedVersion: 2, StatementOrSectionID: "AC-2.3"},
	}
	pending := []ProposalRef{
		{Tier: "system_design", ID: "component-http-api", Version: 45},
		{Tier: "task_context", ID: "component-http-api"},
		{Tier: "system_design", ID: "component-unrelated", Version: 2},
		{Tier: "system_design", ID: "component-http-api", Version: 44},
		{Tier: "decision", ID: "DEC-90"},
		{Tier: "requirement", ID: "req-checkpoints", Version: 3},
		{Tier: "system_design", ID: "component-http-api", Version: 44},
	}
	in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, pending)
	in.Capabilities = map[core.Capability]bool{core.CapabilityConfirmDocuments: true}
	got := Project(in)
	if got.Kind != KindAgentQuestion || got.Actor != ActorOperator || !got.Judgment {
		t.Fatalf("next action = %s/%s judgment=%v", got.Actor, got.Kind, got.Judgment)
	}
	wantProposals := []ProposalRef{
		{Tier: "requirement", ID: "req-checkpoints", Version: 3},
		{Tier: "system_design", ID: "component-http-api", Version: 44},
		{Tier: "system_design", ID: "component-http-api", Version: 45},
	}
	if !reflect.DeepEqual(got.Details.PendingProposals, wantProposals) {
		t.Fatalf("pending_proposals = %+v, want %+v", got.Details.PendingProposals, wantProposals)
	}
	if got.Label != "Cited revisions need a decision" ||
		got.Summary != "The agent asks you to confirm or dismiss proposed revisions to cited documents, then recover the order with direction." ||
		got.Question != "Will you confirm or dismiss the cited revisions, then recover the order with direction?" {
		t.Fatalf("copy = %q / %q / %q", got.Label, got.Summary, got.Question)
	}
	if got.Details.Checkpoint != "Confirm component-http-api v44." || got.Details.CheckpointClass != core.WorkOrderCheckpointClassAuthorityConflict || !reflect.DeepEqual(got.Details.Citations, documentCitationRefs(citations)) {
		t.Fatalf("details = %+v", got.Details)
	}
	wantChoices := []Choice{
		{ID: "confirm:requirement:req-checkpoints:3", Label: "Confirm req-checkpoints v3", Effect: citedConfirmEffect, Method: "POST", Path: "/v1/requirements/req-checkpoints/versions/3/confirm", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "dismiss:requirement:req-checkpoints:3", Label: "Dismiss req-checkpoints v3", Effect: citedDismissEffect, Method: "POST", Path: "/v1/requirements/req-checkpoints/versions/3/dismiss", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "confirm:system_design:component-http-api:44", Label: "Confirm component-http-api v44", Effect: citedConfirmEffect, Method: "POST", Path: "/v1/system-designs/component-http-api/versions/44/confirm", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "dismiss:system_design:component-http-api:44", Label: "Dismiss component-http-api v44", Effect: citedDismissEffect, Method: "POST", Path: "/v1/system-designs/component-http-api/versions/44/dismiss", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "confirm:system_design:component-http-api:45", Label: "Confirm component-http-api v45", Effect: citedConfirmEffect, Method: "POST", Path: "/v1/system-designs/component-http-api/versions/45/confirm", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "dismiss:system_design:component-http-api:45", Label: "Dismiss component-http-api v45", Effect: citedDismissEffect, Method: "POST", Path: "/v1/system-designs/component-http-api/versions/45/dismiss", Capability: string(core.CapabilityConfirmDocuments), Allowed: true},
		{ID: "answer", Label: "Answer…", Effect: "Recovers the order with direction.", Method: "POST", Path: "/v1/work-orders/question/recover", Capability: string(core.CapabilityRecoverWork), Allowed: false},
	}
	if !reflect.DeepEqual(got.Choices, wantChoices) {
		t.Fatalf("choices = %+v\nwant %+v", got.Choices, wantChoices)
	}

	in.Capabilities = map[core.Capability]bool{core.CapabilityRecoverWork: true}
	recoverOnly := Project(in)
	for _, choice := range recoverOnly.Choices {
		if choice.Allowed != (choice.ID == "answer") {
			t.Fatalf("recover_work only: choice %s allowed=%v", choice.ID, choice.Allowed)
		}
	}
}

func TestAgentQuestionAuthorityConflictWithoutProposalsAsksForAuthorship(t *testing.T) {
	now := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-http-api", CitedVersion: 43}}
	pending := []ProposalRef{{Tier: "system_design", ID: "component-unrelated", Version: 2}, {Tier: "task_context", ID: "component-http-api"}}
	in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, pending)
	in.Capabilities = allCaps()
	got := Project(in)
	if got.Kind != KindAgentQuestion || got.Label != "Cited documents need a revision" ||
		got.Summary != "The agent asks you to author a revision of the cited documents, then recover the order with direction." ||
		got.Question != "Will you author a revision of the cited documents, then recover the order with direction?" {
		t.Fatalf("next action = %s %q / %q / %q", got.Kind, got.Label, got.Summary, got.Question)
	}
	if len(got.Details.PendingProposals) != 0 || len(got.Choices) != 1 || got.Choices[0].ID != "answer" || !got.Choices[0].Allowed {
		t.Fatalf("proposals = %+v choices = %+v", got.Details.PendingProposals, got.Choices)
	}
}

// An unclassified or other-class checkpoint keeps the base entry and never
// lists proposals, even when a cited document has one.
func TestAgentQuestionUnclassifiedCheckpointKeepsBaseEntry(t *testing.T) {
	now := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-http-api", CitedVersion: 43}}
	pending := []ProposalRef{{Tier: "system_design", ID: "component-http-api", Version: 44}}
	for _, class := range []string{"", "other_class"} {
		in := checkpointInput(now, class, citations, pending)
		in.Capabilities = allCaps()
		got := Project(in)
		if got.Kind != KindAgentQuestion || got.Label != "Agent question" || got.Summary != "The agent stopped for a decision." || got.Question != "Answer the agent?" {
			t.Fatalf("class %q: %s %q / %q / %q", class, got.Kind, got.Label, got.Summary, got.Question)
		}
		if len(got.Details.PendingProposals) != 0 || len(got.Choices) != 1 || got.Choices[0].ID != "answer" {
			t.Fatalf("class %q: proposals = %+v choices = %+v", class, got.Details.PendingProposals, got.Choices)
		}
	}
}

// Cited proposals are presentation only: they never select a row. A
// checkpoint release that also matches row 14 stays an agent question and
// records the stall as a secondary signal.
func TestAgentQuestionPrecedenceWithCitedProposalsAndStall(t *testing.T) {
	now := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-http-api", CitedVersion: 43}}
	in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, []ProposalRef{{Tier: "system_design", ID: "component-http-api", Version: 44}})
	in.Orders[0].RetrySuppressed = true
	got := Project(in)
	if got.Kind != KindAgentQuestion {
		t.Fatalf("kind = %s, want agent_question", got.Kind)
	}
	if hasSecondary(got, "document_proposal") || !hasSecondary(got, KindStalled) {
		t.Fatalf("secondary = %+v, want stalled and no document_proposal", got.Details.Secondary)
	}
}

func TestCitedProposalsDeduplicateAndOrder(t *testing.T) {
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "b"}, {DocumentID: "a"}, {DocumentID: "b"}}
	pending := []ProposalRef{
		{Tier: "system_design", ID: "b", Version: 2}, {Tier: "system_design", ID: "a", Version: 9},
		{Tier: "system_design", ID: "b", Version: 1}, {Tier: "system_design", ID: "b", Version: 2},
		{Tier: "requirement", ID: "b", Version: 4}, {Tier: "system_design", ID: "c", Version: 1},
	}
	want := []ProposalRef{
		{Tier: "requirement", ID: "b", Version: 4}, {Tier: "system_design", ID: "a", Version: 9},
		{Tier: "system_design", ID: "b", Version: 1}, {Tier: "system_design", ID: "b", Version: 2},
	}
	if got := CitedProposals(citations, CitedAuthorityFacts{Pending: pending}); !reflect.DeepEqual(got, want) {
		t.Fatalf("cited = %+v, want %+v", got, want)
	}
}

// An operator recovery clears the released outcome and suppression, records
// the direction, and keeps the checkpoint for history. The resumed order then
// projects as ordinary queued work with no recover-route choice and no row-9
// secondary, for every checkpoint class, even when a caller supplies a stale
// checkpoint marker (feature-operator-next-action NA-3 row 9;
// req-operator-next-action AC-1.4, AC-1.6).
func TestAgentQuestionResumedOrderProjectsAsQueuedWork(t *testing.T) {
	now := time.Date(2026, 10, 17, 10, 25, 46, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: "feature-operator-next-action", CitedVersion: 20},
		{DocumentID: "component-work-orders", CitedVersion: 52, StatementOrSectionID: "Next action"},
	}
	for _, class := range []string{core.WorkOrderCheckpointClassAuthorityConflict, ""} {
		released := checkpointInput(now, class, citations, nil)
		released.Capabilities = allCaps()
		if got := Project(released); got.Kind != KindAgentQuestion || !hasChoice(got, "answer") {
			t.Fatalf("class %q released: %s choices %+v, want agent_question with answer", class, got.Kind, got.Choices)
		}

		resumed := resumedInput(released)
		got := Project(resumed)
		if got.Kind != KindQueued || got.Actor != ActorAgent || got.Judgment {
			t.Fatalf("class %q resumed: %s/%s judgment=%v, want agent queued", class, got.Actor, got.Kind, got.Judgment)
		}
		if got.CurrentOrder == nil || got.CurrentOrder.ID != "question" {
			t.Fatalf("class %q resumed: current order %+v, want question", class, got.CurrentOrder)
		}
		if hasSecondary(got, KindAgentQuestion) {
			t.Fatalf("class %q resumed: secondary %+v includes agent_question", class, got.Details.Secondary)
		}
		for _, id := range []string{"answer", "recover", "record_dispositions"} {
			if hasChoice(got, id) {
				t.Fatalf("class %q resumed: offered %s in %+v", class, id, got.Choices)
			}
		}
		if got.Details.Checkpoint != "" || got.Details.CheckpointClass != "" || len(got.Details.Citations) != 0 {
			t.Fatalf("class %q resumed: details carry the answered checkpoint %+v", class, got.Details)
		}
	}
}

// resumedInput is the 261016-cdb507 shape after an operator recovery: the
// order is queued and claimable, its outcome and suppression are cleared, the
// direction and redispatch count are set, and the checkpoint stays. The stale
// marker from the released input stays too, so the projection's own guard is
// what keeps row 9 from matching.
func resumedInput(released Input) Input {
	resumed := released
	order := released.Orders[0]
	order.LastAttemptOutcome = ""
	order.RetrySuppressed = false
	order.Claimable = true
	order.OperatorDirection = "Continue under the newly confirmed authority."
	order.RedispatchCount = 1
	order.LastFailureMessage = core.WorkOrderReleaseReasonOperatorCheckpointReached
	order.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: released.Markers.Checkpoint, Class: released.Markers.CheckpointClass, Citations: released.Markers.Citations}
	resumed.Orders = []core.WorkOrder{order}
	return resumed
}

func checkpointInput(now time.Time, class string, citations []core.WorkOrderAuthorityConflictCitation, pending []ProposalRef) Input {
	return Input{
		Task:             core.Task{ID: "task", State: core.TaskRunning},
		Orders:           []core.WorkOrder{{ID: "question", State: core.WorkOrderQueued, Stage: core.StageImplement, LastAttemptID: "attempt", LastAttemptOutcome: core.WorkOrderOutcomeReleased}},
		Markers:          Markers{CheckpointDecision: true, Checkpoint: "Confirm component-http-api v44.", CheckpointClass: class, Citations: citations},
		PendingProposals: pending,
		Now:              now,
	}
}

// The checkpoint cites each document at two versions, a newer version of each
// document than the highest cited one is confirmed, and the task pin of one
// cited design lags. The question then asks for recovery only, the answer
// choice suggests the direction naming the confirmed versions, and its effect
// names the re-pin that recovery performs.
func TestAgentQuestionConfirmedCitedRevisionsAsksForRecovery(t *testing.T) {
	now := time.Date(2026, 10, 22, 14, 22, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: "req-installation-and-agent-guidance", CitedVersion: 7, StatementOrSectionID: "REQ-8"},
		{DocumentID: "req-installation-and-agent-guidance", CitedVersion: 8, StatementOrSectionID: "AC-10.5"},
		{DocumentID: "component-installer", CitedVersion: 9},
		{DocumentID: "component-installer", CitedVersion: 10},
		{DocumentID: "component-agent-skill", CitedVersion: 5, StatementOrSectionID: "Standing guidance"},
		{DocumentID: "component-agent-skill", CitedVersion: 9, StatementOrSectionID: "Skill file"},
	}
	in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, []ProposalRef{{Tier: "system_design", ID: "component-unrelated", Version: 2}})
	in.Capabilities = allCaps()
	in.CitedDocuments = map[string]CitedDocument{
		"req-installation-and-agent-guidance": {CurrentVersion: 9},
		"component-installer":                 {CurrentVersion: 11, PinnedVersion: 11},
		"component-agent-skill":               {CurrentVersion: 10, PinnedVersion: 5},
	}
	got := Project(in)
	if got.Kind != KindAgentQuestion || got.Actor != ActorOperator || !got.Judgment || got.Label != "Cited revisions are confirmed" ||
		got.Summary != "The cited documents have newer confirmed versions. Recover the order with direction to continue." ||
		got.Question != "Recover the order with direction to continue under the confirmed versions?" {
		t.Fatalf("next action = %s/%s %q / %q / %q", got.Actor, got.Kind, got.Label, got.Summary, got.Question)
	}
	if strings.Contains(got.Question, "author") || len(got.Details.PendingProposals) != 0 || !reflect.DeepEqual(got.Details.Citations, documentCitationRefs(citations)) {
		t.Fatalf("question %q proposals %+v citations %+v", got.Question, got.Details.PendingProposals, got.Details.Citations)
	}
	direction := "Continue under the newly confirmed authority: req-installation-and-agent-guidance v9, component-installer v11, component-agent-skill v10."
	want := []Choice{{
		ID: "answer", Label: "Recover with direction…",
		Effect: "Recovers the order. Suggested direction: " + direction + " Recovery also re-pins component-agent-skill from v5 to v10.",
		Method: "POST", Path: "/v1/work-orders/question/recover", Capability: string(core.CapabilityRecoverWork), Allowed: true, Direction: direction,
	}}
	if !reflect.DeepEqual(got.Choices, want) {
		t.Fatalf("choices = %+v\nwant %+v", got.Choices, want)
	}

	// The suggestion is presentation only: an order the recover route would
	// refuse omits the choice with the route's text, as for every answer.
	refused := in
	refused.Orders = append([]core.WorkOrder(nil), in.Orders...)
	refused.Orders[0].LastAttemptOutcome = ""
	if hasChoice(Project(refused), "answer") {
		t.Fatal("a resumed order offered the recovery choice")
	}
}

// A partial confirmation, a missing cited document, or a cited document whose
// confirmed version is not newer than its highest citation keeps the
// authorship question, because the agent already knew that version when it
// stopped. A lagging pin still names its re-pin. Once the confirmed version
// passes every cited version, the answer suggests the direction.
func TestAgentQuestionPartialConfirmationKeepsAuthorshipQuestion(t *testing.T) {
	now := time.Date(2026, 10, 22, 14, 22, 0, 0, time.UTC)
	twoDocuments := []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: "req-checkpoints", CitedVersion: 2},
		{DocumentID: "component-http-api", CitedVersion: 43},
	}
	twoVersions := []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: "req-checkpoints", CitedVersion: 2},
		{DocumentID: "req-checkpoints", CitedVersion: 4},
	}
	highestFirst := []core.WorkOrderAuthorityConflictCitation{twoVersions[1], twoVersions[0]}
	const ready = "Continue under the newly confirmed authority: req-checkpoints v5."
	for name, tc := range map[string]struct {
		citations []core.WorkOrderAuthorityConflictCitation
		documents map[string]CitedDocument
		repin     string
		direction string
	}{
		"one unconfirmed": {citations: twoDocuments, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 3}, "component-http-api": {CurrentVersion: 43, PinnedVersion: 41}},
			repin: " Recovery also re-pins component-http-api from v41 to v43."},
		"one missing":                   {citations: twoDocuments, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 3}}},
		"none read":                     {citations: twoDocuments},
		"v2 and v4 cited, v3 confirmed": {citations: twoVersions, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 3}}},
		"v2 and v4 cited, v4 confirmed": {citations: twoVersions, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 4}}},
		"v2 and v4 cited, v5 confirmed": {citations: twoVersions, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 5}}, direction: ready},
		"v4 cited first, v3 confirmed":  {citations: highestFirst, documents: map[string]CitedDocument{"req-checkpoints": {CurrentVersion: 3}}},
	} {
		t.Run(name, func(t *testing.T) {
			in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, tc.citations, nil)
			in.Capabilities = allCaps()
			in.CitedDocuments = tc.documents
			got := Project(in)
			if len(got.Choices) != 1 || got.Choices[0].ID != "answer" {
				t.Fatalf("choices %+v, want one answer", got.Choices)
			}
			answer := got.Choices[0]
			if answer.Direction != tc.direction {
				t.Fatalf("direction %q, want %q", answer.Direction, tc.direction)
			}
			wantQuestion, wantLabel, wantEffect := "Cited documents need a revision", "Answer…", "Recovers the order with direction."
			if tc.direction != "" {
				wantQuestion, wantLabel, wantEffect = "Cited revisions are confirmed", "Recover with direction…", "Recovers the order. Suggested direction: "+tc.direction
			}
			if got.Label != wantQuestion || answer.Label != wantLabel || answer.Effect != wantEffect+tc.repin {
				t.Fatalf("%q answer %+v, want %q / %q / %q", got.Label, answer, wantQuestion, wantLabel, wantEffect+tc.repin)
			}
		})
	}
}

// A pending proposal on a cited document keeps the decision question even
// when the cited documents already carry newer confirmed versions, and the
// answer choice still names a lagging pin.
func TestAgentQuestionPendingProposalOutranksConfirmedCase(t *testing.T) {
	now := time.Date(2026, 10, 22, 14, 22, 0, 0, time.UTC)
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-agent-skill", CitedVersion: 5}}
	in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, []ProposalRef{{Tier: "system_design", ID: "component-agent-skill", Version: 9}})
	in.Capabilities = allCaps()
	in.CitedDocuments = map[string]CitedDocument{"component-agent-skill": {CurrentVersion: 8, PinnedVersion: 5}}
	got := Project(in)
	if got.Label != "Cited revisions need a decision" || len(got.Choices) != 3 {
		t.Fatalf("%q choices %+v", got.Label, got.Choices)
	}
	answer := got.Choices[2]
	if answer.ID != "answer" || answer.Direction != "" || answer.Effect != "Recovers the order with direction. Recovery also re-pins component-agent-skill from v5 to v8." {
		t.Fatalf("answer = %+v", answer)
	}
}

// documentCitationRefs is how details state document citations: unchanged.
func documentCitationRefs(citations []core.WorkOrderAuthorityConflictCitation) []CitationRef {
	out := make([]CitationRef, len(citations))
	for i, citation := range citations {
		out[i] = CitationRef{DocumentID: citation.DocumentID, CitedVersion: citation.CitedVersion, StatementOrSectionID: citation.StatementOrSectionID}
	}
	return out
}

// The suggested direction is the sentence an authority-confirmed recovery
// records (feature-bounded-automatic-recovery AR-3a). It names a document by
// its new version and a decision by its replacement, each once, in
// first-citation order (DEC-199).
func TestConfirmedAuthorityDirectionNamesEachDocumentOnce(t *testing.T) {
	citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "b", CitedVersion: 1}, {DocumentID: "a", CitedVersion: 2}, {DocumentID: "b", CitedVersion: 3}}
	ids := CitedDocumentIDs(citations)
	if !reflect.DeepEqual(ids, []string{"b", "a"}) {
		t.Fatalf("ids = %v", ids)
	}
	documents := func(a, b int) CitedAuthorityFacts {
		return CitedAuthorityFacts{Documents: map[string]CitedDocument{"a": {CurrentVersion: a}, "b": {CurrentVersion: b}}, Decisions: decisionFacts("DEC-1 superseded by DEC-2", "DEC-2 confirmed for DEC-1")}
	}
	if got := ConfirmedAuthorityDirection(ids, documents(3, 4)); got != "Continue under the newly confirmed authority: b v4, a v3." {
		t.Fatalf("direction = %q", got)
	}
	mixed := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "b", CitedVersion: 1}, {DocumentID: "DEC-1"}, {DocumentID: "a", CitedVersion: 2}, {DocumentID: "DEC-1", StatementOrSectionID: "2"}, {DocumentID: "b", CitedVersion: 3}}
	if got := ResolveCitedAuthority(mixed, documents(3, 4)); !got.Answered || got.Direction != "Continue under the newly confirmed authority: b v4, DEC-1 by DEC-2, a v3." {
		t.Fatalf("mixed answer = %+v", got)
	}
	// A decision beside the documents changes nothing about the versions: each
	// document must pass every version that its citations name.
	for name, cited := range map[string][]core.WorkOrderAuthorityConflictCitation{"documents only": citations, "with a replaced decision": mixed} {
		for _, b := range []int{2, 1} {
			if CitedRevisionsConfirmed(cited, documents(3, b)) {
				t.Fatalf("%s: b v%d is not newer than its citation at v3, want unconfirmed", name, b)
			}
		}
		if !CitedRevisionsConfirmed(cited, documents(3, 4)) {
			t.Fatalf("%s: every document is newer than each of its citations, want confirmed", name)
		}
	}
	if CitedRevisionsConfirmed(nil, documents(3, 0)) {
		t.Fatal("a checkpoint without citations is never confirmed")
	}
}

// decisionFacts indexes decisions written as "ID status [by|for ID]...": by
// names the replacement, and for names the decision it replaces.
func decisionFacts(rows ...string) map[string]core.Decision {
	out := map[string]core.Decision{}
	for _, row := range rows {
		fields := strings.Fields(row)
		decision := core.Decision{ID: fields[0], Statement: "Statement of " + fields[0], Status: core.DecisionStatus(fields[1])}
		for i := 2; i+1 < len(fields); i += 2 {
			if fields[i] == "by" {
				decision.SupersededBy = fields[i+1]
			} else {
				decision.Supersedes = fields[i+1]
			}
		}
		out[decision.ID] = decision
	}
	return out
}

// Each state of a cited decision, alone and beside a document citation in
// both orders, gives one set of offers, one withheld reason, and one
// suggested direction (component-work-orders rule 9; component-next-action
// rule 5; DEC-199).
func TestAgentQuestionCitedDecisionStates(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	const (
		proposed = "Cited proposals need a decision"
		answered = "Every cited conflict has an answer"
		needed   = "A cited conflict needs an answer"
		withheld = "DEC-1 was replaced by DEC-2. You can dismiss DEC-3."
	)
	states := []struct {
		name      string
		decisions map[string]core.Decision
		offers    []string
		refusals  []Refusal
		successor string
	}{
		{name: "a confirmed alone", decisions: decisionFacts("DEC-1 confirmed")},
		{name: "b one proposed", decisions: decisionFacts("DEC-1 confirmed", "DEC-2 proposed for DEC-1"),
			offers: []string{"confirm DEC-2", "dismiss DEC-2"}},
		{name: "c two proposed", decisions: decisionFacts("DEC-1 confirmed", "DEC-10 proposed for DEC-1", "DEC-9 proposed for DEC-1"),
			offers: []string{"confirm DEC-9", "dismiss DEC-9", "confirm DEC-10", "dismiss DEC-10"}},
		{name: "d one won, one proposed", decisions: decisionFacts("DEC-1 superseded by DEC-2", "DEC-2 confirmed for DEC-1", "DEC-3 proposed for DEC-1"),
			offers: []string{"dismiss DEC-3"}, refusals: []Refusal{{Choice: "confirm:decision:DEC-3", Text: withheld}}, successor: "DEC-2"},
		{name: "e replaced", decisions: decisionFacts("DEC-1 superseded by DEC-2", "DEC-2 confirmed for DEC-1"), successor: "DEC-2"},
		{name: "f replaced twice, proposal on the middle", decisions: decisionFacts("DEC-1 superseded by DEC-2", "DEC-2 superseded by DEC-3 for DEC-1", "DEC-3 confirmed for DEC-2", "DEC-4 proposed for DEC-2"), successor: "DEC-3"},
		{name: "g last proposal dismissed", decisions: decisionFacts("DEC-1 confirmed", "DEC-2 dismissed for DEC-1")},
		{name: "unread decision", decisions: nil},
		{name: "missing replacement", decisions: decisionFacts("DEC-1 superseded by DEC-2")},
		{name: "link on one side only", decisions: decisionFacts("DEC-1 superseded by DEC-2", "DEC-2 confirmed")},
		{name: "cycle", decisions: decisionFacts("DEC-1 superseded by DEC-2 for DEC-2", "DEC-2 superseded by DEC-1 for DEC-1")},
	}
	documents := []struct {
		name            string
		current         int
		pending         int
		answered, holds bool
	}{
		{name: "no document", answered: true},
		{name: "unchanged document", current: 1},
		{name: "pending version", current: 1, pending: 2, holds: true},
		{name: "newer version", current: 2, answered: true},
		{name: "pending above a newer version", current: 2, pending: 3, answered: true, holds: true},
	}
	for _, state := range states {
		for _, document := range documents {
			for _, shape := range []string{"once", "twice", "reversed"} {
				if document.current == 0 && shape == "reversed" {
					continue
				}
				t.Run(state.name+"/"+document.name+"/"+shape, func(t *testing.T) {
					citations := []core.WorkOrderAuthorityConflictCitation{{DocumentID: "DEC-1"}}
					if shape == "twice" {
						citations = append(citations, core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-1", StatementOrSectionID: "3"})
					}
					named := "DEC-1 by " + state.successor
					if document.current > 0 {
						cited := core.WorkOrderAuthorityConflictCitation{DocumentID: "req-a", CitedVersion: 1}
						if shape == "reversed" {
							citations, named = append([]core.WorkOrderAuthorityConflictCitation{cited}, citations...), "req-a v2, "+named
						} else {
							citations, named = append(citations, cited), named+", req-a v2"
						}
					}
					in := checkpointInput(now, core.WorkOrderCheckpointClassAuthorityConflict, citations, []ProposalRef{{Tier: "decision", ID: "DEC-1"}, {Tier: "system_design", ID: "component-unrelated", Version: 2}})
					in.Capabilities, in.CitedDecisions = allCaps(), state.decisions
					in.CitedDocuments = map[string]CitedDocument{"req-a": {CurrentVersion: document.current}}
					offers := slices.Clone(state.offers)
					if document.holds {
						in.PendingProposals = append(in.PendingProposals, ProposalRef{Tier: "requirement", ID: "req-a", Version: document.pending})
						name := fmt.Sprintf("req-a v%d", document.pending)
						offers = append(offers, "confirm "+name, "dismiss "+name)
					}
					direction := ""
					label := needed
					switch {
					case len(offers) > 0:
						label = proposed
					case state.successor != "" && document.answered:
						label, direction = answered, "Continue under the newly confirmed authority: "+named+"."
					}

					got := Project(in)
					if got.Kind != KindAgentQuestion || got.Label != label {
						t.Fatalf("next action = %s %q, want %q", got.Kind, got.Label, label)
					}
					var offered []string
					for _, choice := range got.Choices {
						if choice.ID == "answer" {
							if choice.Direction != direction || !choice.Allowed {
								t.Fatalf("answer = %+v, want direction %q", choice, direction)
							}
							continue
						}
						offered = append(offered, strings.ToLower(choice.Label[:1])+choice.Label[1:])
						if id, isDecision := strings.CutPrefix(choice.Label[len("confirm "):], "DEC-"); isDecision {
							act := choice.Label[:len("confirm")]
							if want := "/v1/decisions/DEC-" + id + "/" + strings.ToLower(act); choice.Path != want || choice.Method != "POST" || choice.Capability != string(core.CapabilityConfirmDocuments) || strings.Contains(choice.Effect, " v0") {
								t.Fatalf("decision choice = %+v, want POST %s", choice, want)
							}
						}
					}
					if !slices.Equal(offered, offers) || !hasChoice(got, "answer") {
						t.Fatalf("offers = %q, want %q and an answer", offered, offers)
					}
					if !reflect.DeepEqual(got.Details.Refusals, state.refusals) {
						t.Fatalf("refusals = %+v, want %+v", got.Details.Refusals, state.refusals)
					}
					for _, ref := range got.Details.PendingProposals {
						if ref.Tier != "decision" {
							continue
						}
						wantConfirm := slices.Contains(state.offers, "confirm "+ref.ID)
						if ref.Supersedes != "DEC-1" || ref.Version != 0 || ref.CanConfirm == nil || *ref.CanConfirm != wantConfirm || (ref.ConfirmWithheldReason == "") != wantConfirm {
							t.Fatalf("proposal = %+v, want can_confirm %v", ref, wantConfirm)
						}
					}
					if len(got.Details.Citations) != len(citations) {
						t.Fatalf("citations = %+v", got.Details.Citations)
					}
					for i, ref := range got.Details.Citations {
						raw, err := json.Marshal(ref)
						if err != nil {
							t.Fatal(err)
						}
						if ref.DocumentID == "req-a" {
							if want := `{"document_id":"req-a","cited_version":1}`; string(raw) != want {
								t.Fatalf("document citation = %s, want %s", raw, want)
							}
							continue
						}
						if ref.DocumentKind != "decision" || ref.StatementOrSectionID != citations[i].StatementOrSectionID || ref.ConfirmedSuccessorID != state.successor || ref.NewerConfirmed != (state.successor != "") || strings.Contains(string(raw), "version") {
							t.Fatalf("decision citation = %s, want successor %q and no version", raw, state.successor)
						}
					}
				})
			}
		}
	}
}

// A chain of exactly the limit resolves to its last decision. One more
// replacement leaves only that citation unanswered and names no decision from
// the middle (DEC-199).
func TestResolveCitedAuthorityReplacementLimit(t *testing.T) {
	for _, tc := range []struct {
		replacements int
		successor    string
	}{{1, "DEC-101"}, {MaxDecisionReplacements, fmt.Sprintf("DEC-%d", 100+MaxDecisionReplacements)}, {MaxDecisionReplacements + 1, ""}} {
		rows := []string{"DEC-1 superseded by DEC-2", "DEC-2 confirmed for DEC-1", fmt.Sprintf("DEC-%d confirmed for DEC-%d", 100+tc.replacements, 99+tc.replacements)}
		for i := range tc.replacements {
			rows = append(rows, fmt.Sprintf("DEC-%d superseded by DEC-%d for DEC-%d", 100+i, 101+i, 99+i))
		}
		got := ResolveCitedAuthority([]core.WorkOrderAuthorityConflictCitation{{DocumentID: "DEC-100"}, {DocumentID: "DEC-1"}}, CitedAuthorityFacts{Decisions: decisionFacts(rows...)})
		if got.Citations[0].Successor != tc.successor || got.Citations[1].Successor != "DEC-2" || got.Answered != (tc.successor != "") || (got.Direction == "") != (tc.successor == "") {
			t.Fatalf("%d replacements = %+v, want successor %q", tc.replacements, got, tc.successor)
		}
	}
}
