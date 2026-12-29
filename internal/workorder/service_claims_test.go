package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestReleaseCheckpointDecisionValidationAndCitations(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	now := time.Now().UTC()
	task := core.Task{ID: "checkpoint-metadata", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: "checkpoint-session"}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "secret", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	statements := []core.RequirementStatement{{ID: "REQ-1", Statement: "Checkpoints name the decision.", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "The request is distinct."}}}}
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-checkpoint", Title: "Checkpoint"}, core.RequirementVersion{Content: "# Checkpoint authority.\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Checkpoints name the decision.\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: The request is distinct.\n```", Statements: statements, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}

	release := core.WorkOrderRelease{SessionID: claim.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased}
	if _, err = service.ReleaseClaim(ctx, claim, job.ID, release); err == nil || store.RefusalCode(err) != store.RefusalCheckpointRequestRequired || !strings.Contains(store.RefusalCauseText(err), "checkpoint.decision_request is required") {
		t.Fatalf("missing decision request error=%v", err)
	}
	if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil || order.State != core.WorkOrderClaimed {
		t.Fatalf("missing request mutated order=%+v err=%v", order, getErr)
	}
	release.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Resolve the cited conflict.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "missing-document", CitedVersion: 1}}}
	if _, err = service.ReleaseClaim(ctx, claim, job.ID, release); err == nil || store.RefusalCode(err) != store.RefusalCitationDocumentUnknown || !strings.Contains(store.RefusalCauseText(err), "does not exist in this workspace") {
		t.Fatalf("unknown document error=%v", err)
	}
	if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil || order.State != core.WorkOrderClaimed {
		t.Fatalf("unknown document mutated order=%+v err=%v", order, getErr)
	}
	release.Checkpoint.Citations = []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "AC-1.1"},
		{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "AC-9.9"},
	}
	released, err := service.ReleaseClaim(ctx, claim, job.ID, release)
	if err != nil {
		t.Fatal(err)
	}
	if released.Checkpoint == nil || released.Checkpoint.DecisionRequest != "Resolve the cited conflict." || len(released.Checkpoint.Citations) != 2 || released.Checkpoint.Citations[0].StatementOrSectionID != "AC-1.1" || released.Checkpoint.Citations[1].StatementOrSectionID != "" {
		t.Fatalf("normalized checkpoint=%+v", released.Checkpoint)
	}
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == "work_order.released" && strings.Contains(string(event.Payload), `"decision_request":"Resolve the cited conflict."`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("release event omitted checkpoint: %+v", events)
	}

	// Decisions. Every refused row leaves the live claim, and every accepted
	// row releases a fresh claim (component-work-orders rule 9; DEC-199).
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	decide := func(supersedes string, confirm bool) string {
		t.Helper()
		decision, err := st.ProposeDecision(human, core.Decision{Statement: "The queue keeps order.\n\n1. First clause.\n  2) Second clause.\n(3) Third clause.\n10.Not a clause.\nSee 4. inside a line.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		if err == nil && confirm {
			decision, err = st.ConfirmDecision(human, decision.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		return decision.ID
	}
	confirmed, replaced := decide("", true), decide("", true)
	successor, proposed, dismissed := decide(replaced, true), decide(confirmed, false), decide("", false)
	if _, err = st.DismissDecision(human, dismissed); err != nil {
		t.Fatal(err)
	}
	claimAgain := func(session string) core.WorkOrderClaimIdentity {
		t.Helper()
		if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil {
			t.Fatal(getErr)
		} else if order.State != core.WorkOrderClaimed {
			if _, err := storetest.For(st).RecoverWorkOrder(ctx, job.ID, "again-"+session, time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: session, ClientToken: session + "-token", Lease: time.Minute}); err != nil {
				t.Fatal(err)
			}
		}
		order, err := st.GetWorkOrder(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		return core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}
	}
	cite := func(identity core.WorkOrderClaimIdentity, citations ...core.WorkOrderAuthorityConflictCitation) (core.WorkOrder, error) {
		return service.ReleaseClaim(ctx, identity, job.ID, core.WorkOrderRelease{SessionID: identity.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
			Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Resolve the cited conflict.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: citations}})
	}

	// Documents. A whole document does not tell the reader which rule is in
	// conflict, so a citation of a known document must name a clause.
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-checkpoint", Title: "Checkpoint design", Category: "Component design"}, core.SystemDesignVersion{
		Content: "# Checkpoint design\n\n## Skill file\n\nShips the skill.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - packages/checkpoint/**\n```\n", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	// requireReleased reads the stored order and the newest release event, and
	// it expects exactly the wanted citations in both.
	requireReleased := func(name string, want ...core.WorkOrderAuthorityConflictCitation) {
		t.Helper()
		stored, err := st.GetWorkOrder(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State == core.WorkOrderClaimed || stored.SessionID != "" || stored.LastAttemptOutcome != core.WorkOrderOutcomeReleased || stored.Checkpoint == nil || !reflect.DeepEqual(stored.Checkpoint.Citations, want) {
			t.Fatalf("%s: stored order = %+v checkpoint %+v, want a release with citations %+v", name, stored, stored.Checkpoint, want)
		}
		events, err := st.ListEvents(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		var recorded struct {
			Checkpoint core.WorkOrderCheckpoint `json:"checkpoint"`
		}
		for _, event := range events {
			if event.Kind != "work_order.released" {
				continue
			}
			recorded.Checkpoint = core.WorkOrderCheckpoint{}
			if err := json.Unmarshal(event.Payload, &recorded); err != nil {
				t.Fatal(err)
			}
		}
		if !reflect.DeepEqual(recorded.Checkpoint.Citations, want) {
			t.Fatalf("%s: release event citations = %+v, want %+v", name, recorded.Checkpoint.Citations, want)
		}
	}
	validCitation := core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "REQ-1"}
	for _, tc := range []struct {
		name      string
		citations []core.WorkOrderAuthorityConflictCitation
	}{
		{"requirement without a clause", []core.WorkOrderAuthorityConflictCitation{{DocumentID: requirement.ID, CitedVersion: version.Version}}},
		{"requirement with a clause of spaces", []core.WorkOrderAuthorityConflictCitation{{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "  "}}},
		{"design without a clause", []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: designVersion.Version}}},
		{"design with a clause of spaces", []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: designVersion.Version, StatementOrSectionID: "  "}}},
		{"second citation without a clause", []core.WorkOrderAuthorityConflictCitation{validCitation, {DocumentID: design.ID, CitedVersion: designVersion.Version}}},
	} {
		identity := claimAgain("clause-refused")
		before, err := st.GetWorkOrder(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if before.State != core.WorkOrderClaimed || before.SessionID != identity.SessionID {
			t.Fatalf("%s: order before the call = %+v, want a live claim", tc.name, before)
		}
		field := fmt.Sprintf("checkpoint.citations[%d].statement_or_section_id", len(tc.citations)-1)
		_, err = cite(identity, tc.citations...)
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != store.RefusalCitationClauseRequired {
			t.Fatalf("%s: error = %v, want code citation_clause_required", tc.name, err)
		}
		wantStep := &core.RefusalStep{
			Actor: core.RefusalThisAgent,
			Text:  "Give the statement, criterion or section ID in conflict in " + field + ". Then release work order " + job.ID + " again with the session_id that claimed it.",
			Tool:  `release_work_order({"work_order_id":"` + job.ID + `"})`,
		}
		if refusal.Message != "Citation "+field+" is empty." || refusal.Unchanged != "This call did not release the order." || !reflect.DeepEqual(refusal.NextStep, wantStep) || !strings.Contains(store.RefusalCauseText(err), field+" is required") {
			t.Fatalf("%s: refusal = %+v next %+v cause %q, want field %s", tc.name, refusal, refusal.NextStep, store.RefusalCauseText(err), field)
		}
		if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil || !reflect.DeepEqual(order, before) {
			t.Fatalf("%s: refused release changed the claim: %+v err=%v", tc.name, order, getErr)
		}
	}
	// The agent corrects the citation and releases with the claim it kept.
	corrected := core.WorkOrderAuthorityConflictCitation{DocumentID: design.ID, CitedVersion: designVersion.Version, StatementOrSectionID: "Skill file"}
	if _, err = cite(core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: "clause-refused"}, validCitation, corrected); err != nil {
		t.Fatalf("corrected release: %v", err)
	}
	requireReleased("corrected release", validCitation, corrected)
	for i, tc := range []struct {
		name           string
		citation, want core.WorkOrderAuthorityConflictCitation
	}{
		{"known statement", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: " REQ-1 "}, core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "REQ-1"}},
		{"known criterion", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: " AC-1.1 "}, core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "AC-1.1"}},
		{"known heading", core.WorkOrderAuthorityConflictCitation{DocumentID: design.ID, CitedVersion: designVersion.Version, StatementOrSectionID: " Skill file "}, core.WorkOrderAuthorityConflictCitation{DocumentID: design.ID, CitedVersion: designVersion.Version, StatementOrSectionID: "Skill file"}},
		{"unknown criterion", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version, StatementOrSectionID: "AC-9.9"}, core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: version.Version}},
		{"unknown heading", core.WorkOrderAuthorityConflictCitation{DocumentID: design.ID, CitedVersion: designVersion.Version, StatementOrSectionID: "Absent heading"}, core.WorkOrderAuthorityConflictCitation{DocumentID: design.ID, CitedVersion: designVersion.Version}},
		{"unreadable version", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: 99, StatementOrSectionID: "REQ-1"}, core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID, CitedVersion: 99}},
	} {
		if _, err := cite(claimAgain(fmt.Sprintf("document-%d", i)), tc.citation); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		requireReleased(tc.name, tc.want)
	}

	// A decision can stand alone, so its clause stays optional.
	for i, tc := range []struct{ clause, kept string }{
		{"", ""}, {"1", "1"}, {"(1)", "(1)"}, {" 2 ", "2"}, {confirmed + "(3)", confirmed + "(3)"},
		{"4", ""}, {"10", ""}, {"0", ""}, {"01", ""}, {"First clause", ""}, {successor + "(1)", ""}, {"1.", ""},
	} {
		order, err := cite(claimAgain(fmt.Sprintf("accepted-%d", i)), core.WorkOrderAuthorityConflictCitation{DocumentID: " " + confirmed + " ", StatementOrSectionID: tc.clause})
		if err != nil {
			t.Fatalf("clause %q: %v", tc.clause, err)
		}
		if want := (core.WorkOrderAuthorityConflictCitation{DocumentID: confirmed, StatementOrSectionID: tc.kept}); order.State == core.WorkOrderClaimed || order.Checkpoint == nil || len(order.Checkpoint.Citations) != 1 || order.Checkpoint.Citations[0] != want {
			t.Fatalf("clause %q: released order = %+v checkpoint %+v, want citation %+v", tc.clause, order, order.Checkpoint, want)
		}
	}
	for i, tc := range []struct {
		name         string
		citation     core.WorkOrderAuthorityConflictCitation
		code         string
		message, fix string
	}{
		{"version 1", core.WorkOrderAuthorityConflictCitation{DocumentID: confirmed, CitedVersion: 1}, store.RefusalCitationVersionInvalid, "Decision " + confirmed + " has no versions.", "Omit cited_version for " + confirmed + "."},
		{"version -1", core.WorkOrderAuthorityConflictCitation{DocumentID: confirmed, CitedVersion: -1}, store.RefusalCitationVersionInvalid, "Decision " + confirmed + " has no versions.", "Omit cited_version for " + confirmed + "."},
		{"unknown decision with a version", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-999", CitedVersion: 1}, store.RefusalCitationVersionInvalid, "Decision DEC-999 has no versions.", "Omit cited_version for DEC-999."},
		{"unknown decision", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-999"}, store.RefusalCitationDocumentUnknown, "This workspace has no decision DEC-999.", "Check the decision ID and cite a confirmed decision in this workspace."},
		{"proposed", core.WorkOrderAuthorityConflictCitation{DocumentID: proposed}, store.RefusalCitationDocumentUnknown, "Decision " + proposed + " is still proposed.", "Cite a confirmed decision instead of the proposal."},
		{"dismissed", core.WorkOrderAuthorityConflictCitation{DocumentID: dismissed}, store.RefusalCitationDocumentUnknown, "Decision " + dismissed + " was dismissed.", "Cite a confirmed decision instead of the dismissed proposal."},
		{"replaced", core.WorkOrderAuthorityConflictCitation{DocumentID: replaced}, store.RefusalCitationDocumentUnknown, "Decision " + replaced + " was replaced by " + successor + ".", "Check the replacement and cite the current confirmed decision."},
		{"blank", core.WorkOrderAuthorityConflictCitation{DocumentID: "  "}, store.RefusalCitationDocumentRequired, "", ""},
		{"leading zero", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-01"}, store.RefusalCitationVersionInvalid, "", ""},
		{"zero decision", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-0"}, store.RefusalCitationVersionInvalid, "", ""},
		{"no number", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC-"}, store.RefusalCitationVersionInvalid, "", ""},
		{"lower case", core.WorkOrderAuthorityConflictCitation{DocumentID: strings.ToLower(confirmed)}, store.RefusalCitationVersionInvalid, "", ""},
		{"inner space", core.WorkOrderAuthorityConflictCitation{DocumentID: "DEC- 1"}, store.RefusalCitationVersionInvalid, "", ""},
		{"lower case with a version", core.WorkOrderAuthorityConflictCitation{DocumentID: strings.ToLower(confirmed), CitedVersion: 1}, store.RefusalCitationDocumentUnknown, "", ""},
		{"requirement without a version", core.WorkOrderAuthorityConflictCitation{DocumentID: requirement.ID}, store.RefusalCitationVersionInvalid, "", ""},
		{"unknown document without a version", core.WorkOrderAuthorityConflictCitation{DocumentID: "missing-document"}, store.RefusalCitationVersionInvalid, "", ""},
	} {
		identity := claimAgain(fmt.Sprintf("refused-%d", i))
		before, err := st.GetWorkOrder(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cite(identity, tc.citation)
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != tc.code {
			t.Fatalf("%s: error = %v, want code %s", tc.name, err, tc.code)
		}
		if tc.message != "" && (refusal.Message != tc.message || refusal.Unchanged != "This call did not release the order." || refusal.NextStep == nil || refusal.NextStep.Text != tc.fix+" Then release work order "+job.ID+" again with the session_id that claimed it.") {
			t.Fatalf("%s: refusal = %+v next %+v, want %q / %q", tc.name, refusal, refusal.NextStep, tc.message, tc.fix)
		}
		if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil || order.State != core.WorkOrderClaimed || !reflect.DeepEqual(order, before) {
			t.Fatalf("%s: refused release changed the claim: %+v err=%v", tc.name, order, getErr)
		}
	}
	// A store failure is not a refusal, and it releases nothing.
	service.Store = failingDecisionStore{st}
	identity := claimAgain("store-failure")
	if _, err = cite(identity, core.WorkOrderAuthorityConflictCitation{DocumentID: confirmed}); err == nil || store.RefusalCode(err) != "" {
		t.Fatalf("failed decision read = %v, want the plain error", err)
	}
	if order, getErr := st.GetWorkOrder(ctx, job.ID); getErr != nil || order.State != core.WorkOrderClaimed {
		t.Fatalf("failed decision read released the order: %+v err=%v", order, getErr)
	}
}

// failingDecisionStore fails the decision read of a release.
type failingDecisionStore struct{ store.Store }

func (failingDecisionStore) GetDecision(context.Context, string) (core.Decision, error) {
	return core.Decision{}, errors.New("decision read failed")
}

// A System Design citation that names a code-formatted heading keeps its
// clause, with or without the backticks or as the heading's anchor; an
// unknown clause is still dropped to a document-level citation, and an
// over-limit decision request names the rune limit (component-mcp-protocol,
// Checkpoint decision requests on release; req-260820-394cac REQ-1, AC-2.1).
func TestReleaseCheckpointKeepsCodeFormattedHeadingCitations(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	now := time.Now().UTC()
	task := core.Task{ID: "checkpoint-code-heading", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: "code-heading-session"}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "secret", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-installer", Title: "Installer", Category: "Component design"}, core.SystemDesignVersion{
		Content: "# Installer\n\n## `agentdesk context`\n\nPrints guidance.\n\n## Skill file\n\nShips the skill.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - packages/installer/**\n```\n", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
		t.Fatal(err)
	}

	release := core.WorkOrderRelease{SessionID: claim.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: strings.Repeat("é", core.WorkOrderDecisionRequestLimit+1)}}
	if _, err = service.ReleaseClaim(ctx, claim, job.ID, release); err == nil || store.RefusalCode(err) != store.RefusalCheckpointRequestTooLong || store.RefusalCauseText(err) != "checkpoint.decision_request exceeds 1024 Unicode characters (runes)" {
		t.Fatalf("over-limit decision request error=%v", err)
	}
	release.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: strings.Repeat("é", core.WorkOrderDecisionRequestLimit), Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "agentdesk context"},
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "`agentdesk context`"},
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "agentdesk-context"},
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "skill file"},
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "Standing guidance"},
		{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: "``"},
	}}
	released, err := service.ReleaseClaim(ctx, claim, job.ID, release)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agentdesk context", "`agentdesk context`", "agentdesk-context", "skill file", "", ""}
	if released.Checkpoint == nil || len(released.Checkpoint.Citations) != len(want) {
		t.Fatalf("checkpoint=%+v", released.Checkpoint)
	}
	for i, clause := range want {
		if got := released.Checkpoint.Citations[i].StatementOrSectionID; got != clause {
			t.Fatalf("citation %d clause=%q, want %q", i, got, clause)
		}
	}
}

func TestTransientConnectivityFailureClassification(t *testing.T) {
	for _, detail := range []string{
		"failed to connect to websocket wss://example.invalid/responses",
		"dial tcp: lookup example.invalid: nodename nor servname provided",
		"temporary failure in name resolution",
		"read: connection reset by peer",
	} {
		if !transientConnectivityFailure(detail) {
			t.Fatalf("detail was not classified as transient connectivity: %q", detail)
		}
	}
	for _, detail := range []string{"401 unauthorized", "validation failed", "provider usage limit reached"} {
		if transientConnectivityFailure(detail) {
			t.Fatalf("detail was incorrectly classified as transient connectivity: %q", detail)
		}
	}
}

func TestFailureDetailBound(t *testing.T) {
	detail := strings.Repeat("x", failureDetailLimit+100) + " unsupported model "
	bounded := boundedFailureDetail(detail)
	if len(bounded) > failureDetailLimit || !strings.HasSuffix(bounded, "unsupported model") {
		t.Fatalf("bounded detail length=%d suffix=%q", len(bounded), bounded[len(bounded)-20:])
	}
}

func TestProviderUsageLimitMatcher(t *testing.T) {
	for _, fixture := range []struct {
		detail string
		want   bool
	}{
		{"You have reached your usage limit. Try again later.", true},
		{"HTTP 429: too many requests", true},
		{"provider quota has been exceeded", true},
		{"capacity exhausted for this account", true},
		{"harness exited before completing work order", false},
		{"the configured model is unsupported", false},
	} {
		if got := providerUsageLimit(fixture.detail); got != fixture.want {
			t.Fatalf("providerUsageLimit(%q)=%v want %v", fixture.detail, got, fixture.want)
		}
	}
}

// TestRenewClaimWithLeaseCapsAtExecutionDeadline proves the session's chosen
// lease is honored and never passes the fixed execution deadline
// (req-agent-skills AC-2.2; req-delegated-execution AC-1.1).
func TestRenewClaimWithLeaseCapsAtExecutionDeadline(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	now := time.Now().UTC()
	task := core.Task{ID: "renew-lease", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: "renew-session"}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "secret", Lease: time.Minute, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.RenewClaimWithLease(ctx, core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID}, job.ID, time.Minute); err == nil {
		t.Fatal("renewal without a session was accepted")
	}
	renewed, err := service.RenewClaimWithLease(ctx, claim, job.ID, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !renewed.LeaseExpiresAt.After(claimed.LeaseExpiresAt.Add(20*time.Minute)) || renewed.LeaseExpiresAt.After(claimed.ExecutionDeadline) {
		t.Fatalf("renewed lease=%s claimed lease=%s deadline=%s", renewed.LeaseExpiresAt, claimed.LeaseExpiresAt, claimed.ExecutionDeadline)
	}
	capped, err := service.RenewClaimWithLease(ctx, claim, job.ID, 3*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if capped.LeaseExpiresAt.After(claimed.ExecutionDeadline) || !capped.ExecutionDeadline.Equal(claimed.ExecutionDeadline) {
		t.Fatalf("lease %s passed deadline %s", capped.LeaseExpiresAt, capped.ExecutionDeadline)
	}
	if _, err = service.RenewClaimWithLease(ctx, core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-other"), SessionID: claim.SessionID}, job.ID, time.Minute); err == nil {
		t.Fatal("another claimant renewed the claim")
	}
}

// TestReleaseClaimValidatesSessionOutcomeAndCause proves release refuses a
// missing or mismatched session and an unknown outcome or cause before any
// mutation.
func TestReleaseClaimValidatesSessionOutcomeAndCause(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	service := &Service{Store: st}
	now := time.Now().UTC()
	task := core.Task{ID: "release-validation", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner"), SessionID: "release-session"}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID, ClientToken: "secret", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	for name, release := range map[string]core.WorkOrderRelease{
		"missing session":         {Reason: "done", Outcome: core.WorkOrderOutcomeReleased},
		"other session":           {SessionID: "other-session", Reason: "done", Outcome: core.WorkOrderOutcomeReleased},
		"unknown outcome":         {SessionID: claim.SessionID, Reason: "done", Outcome: "vanished"},
		"unknown cause":           {SessionID: claim.SessionID, Reason: "done", Cause: "meteor", Outcome: core.WorkOrderOutcomeReleased},
		"class without citations": {SessionID: claim.SessionID, Reason: "done", Outcome: core.WorkOrderOutcomeReleased, Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: core.WorkOrderCheckpointClassAuthorityConflict}},
	} {
		if _, err := service.ReleaseClaim(ctx, claim, job.ID, release); err == nil {
			t.Fatalf("%s: release accepted", name)
		}
		if order, err := st.GetWorkOrder(ctx, job.ID); err != nil || order.State != core.WorkOrderClaimed {
			t.Fatalf("%s: refused release mutated order=%+v err=%v", name, order, err)
		}
	}
	released, err := service.ReleaseClaim(ctx, claim, job.ID, core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "operator asked", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	if err != nil {
		t.Fatal(err)
	}
	if released.State != core.WorkOrderQueued || released.SessionID != "" || released.WorkerID != "" {
		t.Fatalf("released order=%+v", released)
	}
}

// TestRequestPlanRevisionClaimRequiresSessionAndRationale proves the request
// refuses a blank session or rationale before any mutation.
func TestRequestPlanRevisionClaimRequiresSessionAndRationale(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	service := &Service{Store: store.NewMemory()}
	claim := core.WorkOrderClaimIdentity{ClaimantID: core.TaskRunClaimantID("usr-owner")}
	if _, err := service.RequestPlanRevisionClaim(ctx, claim, "missing-order", "Plan is wrong."); err == nil || !strings.Contains(err.Error(), "session_id is required") {
		t.Fatalf("blank session error=%v", err)
	}
	claim.SessionID = "plan-session"
	if _, err := service.RequestPlanRevisionClaim(ctx, claim, "missing-order", "  "); err == nil || !strings.Contains(err.Error(), "rationale is required") {
		t.Fatalf("blank rationale error=%v", err)
	}
}

// TestWorkOrderRefusalServiceBranches covers the refusals that only the
// work-order service decides: claim and release inputs, the stage timeout,
// and the narrowing of a plain release wait by the workspace recovery policy
// and by a plan revision request's event (feature-refusal-next-step
// change 2). Each row is one cause in one table test.
func TestWorkOrderRefusalServiceBranches(t *testing.T) {
	t.Parallel()
	identity := func(session string) core.WorkOrderClaimIdentity {
		return core.WorkOrderClaimIdentity{ClaimantID: "run:usr_a", SessionID: session}
	}
	claimWith := func(session string) core.WorkOrderClaim {
		return core.WorkOrderClaim{SessionID: session, ClientToken: session + "-token", ClaimantID: "run:usr_a", Agent: "codex", Model: "gpt"}
	}
	release := func(session string) core.WorkOrderRelease {
		return core.WorkOrderRelease{SessionID: session, Reason: "I stop here.", Outcome: core.WorkOrderOutcomeReleased}
	}
	// plainReleased claims and plainly releases the order, so the next
	// claim waits for the factory's recovery.
	plainReleased := func(t *testing.T, id string) (context.Context, store.Store, *Service, core.WorkOrder) {
		t.Helper()
		ctx, st, service, order := newLifecycleService(t, id)
		if _, err := service.Claim(ctx, order.ID, claimWith("first")); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ReleaseClaim(ctx, identity("first"), order.ID, release("first")); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, st, service, stored
	}
	var disabled config.RecoveryPolicy
	if err := json.Unmarshal([]byte(`{"automatic_recoveries":0,"window":"24h"}`), &disabled); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name string
		run  func(t *testing.T) error
		code string
	}{
		{"claim without session", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-session")
			_, err := service.Claim(ctx, order.ID, core.WorkOrderClaim{ClientToken: "t", ClaimantID: "run:usr_a"})
			return err
		}, store.RefusalSessionRequired},
		{"claim without client token", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-token")
			_, err := service.Claim(ctx, order.ID, core.WorkOrderClaim{SessionID: "s", ClaimantID: "run:usr_a"})
			return err
		}, store.RefusalClientTokenRequired},
		{"claim of a blank order ID", func(t *testing.T) error {
			ctx, _, service, _ := newLifecycleService(t, "refusal-blank")
			_, err := service.Claim(ctx, "", claimWith("s"))
			return err
		}, store.RefusalOrderIDRequired},
		{"stage without a timeout", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-timeout")
			service.ConfigProvider = func(context.Context) (*config.Config, error) { return &config.Config{}, nil }
			_, err := service.Claim(ctx, order.ID, claimWith("s"))
			return err
		}, store.RefusalTimeoutUnavailable},
		{"plain release before recovery", func(t *testing.T) error {
			ctx, _, service, order := plainReleased(t, "refusal-plain")
			_, err := service.Claim(ctx, order.ID, claimWith("second"))
			return err
		}, store.RefusalPlainReleaseWait},
		{"plain release with recovery off", func(t *testing.T) error {
			ctx, _, service, order := plainReleased(t, "refusal-disabled")
			service.ConfigProvider = func(context.Context) (*config.Config, error) {
				return &config.Config{Recovery: disabled, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Timeout: time.Hour}}}}, nil
			}
			_, err := service.Claim(ctx, order.ID, claimWith("second"))
			return err
		}, store.RefusalRecoveryDisabled},
		{"release that a plan revision request made", func(t *testing.T) error {
			ctx, st, service, order := plainReleased(t, "refusal-revision")
			if err := st.AppendEvent(ctx, core.Event{TaskID: order.TaskID, Kind: store.PlanRevisionRequestedEventKind, Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "attempt_id": order.LastAttemptID})}); err != nil {
				t.Fatal(err)
			}
			_, err := service.Claim(ctx, order.ID, claimWith("second"))
			return err
		}, store.RefusalRevisionRelease},
		{"renewal without session", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-renew")
			_, err := service.RenewClaimWithLease(ctx, identity(""), order.ID, time.Minute)
			return err
		}, store.RefusalSessionRequired},
		{"release without session", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-release")
			_, err := service.ReleaseClaim(ctx, identity(""), order.ID, release(""))
			return err
		}, store.RefusalSessionRequired},
		{"release with another session", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-mismatch")
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, release("other"))
			if !errors.Is(err, store.ErrWorkOrderClaimLost) {
				t.Fatalf("mismatch lost the lost-claim error: %v", err)
			}
			return err
		}, store.RefusalClaimSessionMismatch},
		{"release cause unsupported", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-cause")
			r := release("first")
			r.Cause = "bogus"
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalReleaseCauseInvalid},
		{"release outcome unsupported", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-outcome")
			r := release("first")
			r.Outcome = "bogus"
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalReleaseOutcomeInvalid},
		{"checkpoint class unknown", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-class")
			r := release("first")
			r.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: "bogus"}
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalCheckpointClassInvalid},
		{"checkpoint citations without class", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-class-required")
			r := release("first")
			r.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "d", CitedVersion: 1}}}
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalCheckpointClassRequired},
		{"authority conflict without citations", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-citations")
			r := release("first")
			r.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: core.WorkOrderCheckpointClassAuthorityConflict}
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalCheckpointCitationsRequired},
		{"citation without document", func(t *testing.T) error {
			ctx, _, service, order := newLifecycleService(t, "refusal-document")
			r := release("first")
			r.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{CitedVersion: 1}}}
			_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
			return err
		}, store.RefusalCitationDocumentRequired},
		{"document citation without a clause", func(t *testing.T) error {
			ctx, st, service, order := newLifecycleService(t, "refusal-clause")
			design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-clause", Title: "Clause design", Category: "Component design"}, core.SystemDesignVersion{
				Content: "# Clause design\n\n## Rules\n\nOne rule.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - packages/clause/**\n```\n", Origin: core.SystemDesignOriginOperator,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
				t.Fatal(err)
			}
			if _, err = service.Claim(ctx, order.ID, claimWith("first")); err != nil {
				t.Fatal(err)
			}
			before, err := st.GetWorkOrder(ctx, order.ID)
			if err != nil || before.State != core.WorkOrderClaimed {
				t.Fatalf("order before the call = %+v err=%v, want a live claim", before, err)
			}
			cite := func(clause string) error {
				r := release("first")
				r.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "Decide.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: version.Version, StatementOrSectionID: clause}}}
				_, err := service.ReleaseClaim(ctx, identity("first"), order.ID, r)
				return err
			}
			refused := cite("")
			if after, err := st.GetWorkOrder(ctx, order.ID); err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("refused release (%v) changed the claim: %+v err=%v", refused, after, err)
			}
			if err := cite("Rules"); err != nil {
				t.Fatalf("release with the design's heading: %v", err)
			}
			if after, err := st.GetWorkOrder(ctx, order.ID); err != nil || after.State == core.WorkOrderClaimed || after.Checkpoint == nil || len(after.Checkpoint.Citations) != 1 || after.Checkpoint.Citations[0].StatementOrSectionID != "Rules" {
				t.Fatalf("released order = %+v err=%v, want the heading stored", after, err)
			}
			return refused
		}, store.RefusalCitationClauseRequired},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := row.run(t)
			if code := store.RefusalCode(err); code != row.code {
				t.Fatalf("code = %q (err %v), want %q", code, err, row.code)
			}
			for _, retired := range []string{"claimant_id is required", "operator recovery is required", "requires redispatch"} {
				if strings.Contains(err.Error(), retired) {
					t.Fatalf("err %q keeps the retired sentence %q", err, retired)
				}
			}
		})
	}
}

// TestPlainReleaseClaimRefusalFollowsTheRecoveryWindow is the regression for
// a plain release after the window's last automatic recovery. The clock has
// recovered the order as often as the policy allows, the agent releases it
// again, and a session claims before the clock's next check. In the same
// window the claim answers the exhausted-recovery stop with the operator as
// actor; in a window that has rolled it answers the factory's wait. Either
// refusal reads the clock's decision only: the order, its ledger, and the
// task's events stay as they were (feature-refusal-next-step change 2;
// DEC-185(1)).
func TestPlainReleaseClaimRefusalFollowsTheRecoveryWindow(t *testing.T) {
	t.Parallel()
	policy := config.DefaultRecoveryPolicy()
	for _, c := range []struct {
		name  string
		start time.Time
		code  string
		actor core.RefusalActor
	}{
		{"exhausted", time.Now().UTC(), store.RefusalAutomaticRecoveryExhausted, core.RefusalOperator},
		{"rolled", time.Now().UTC().Add(-2 * policy.Window), store.RefusalPlainReleaseWait, core.RefusalFactory},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx, st, service, order := newLifecycleService(t, "window-"+c.name)
			tick := func(at time.Time) int {
				t.Helper()
				acted, err := taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdTimeout, func(lease taskops.TaskLease) (int, error) {
					return st.ApplyWorkOrderClock(ctx, lease, order.TaskID, at)
				})
				if err != nil {
					t.Fatal(err)
				}
				return acted
			}
			stored := func() core.WorkOrder {
				t.Helper()
				got, err := st.GetWorkOrder(ctx, order.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			releaseOnce := func(session string) {
				t.Helper()
				claim := core.WorkOrderClaim{SessionID: session, ClientToken: session + "-token", ClaimantID: "run:usr_a", Agent: "codex", Model: "gpt"}
				if _, err := service.Claim(ctx, order.ID, claim); err != nil {
					t.Fatalf("claim %s: %v", session, err)
				}
				release := core.WorkOrderRelease{SessionID: session, Reason: "I stop here.", Outcome: core.WorkOrderOutcomeReleased}
				if _, err := service.ReleaseClaim(ctx, core.WorkOrderClaimIdentity{ClaimantID: "run:usr_a", SessionID: session}, order.ID, release); err != nil {
					t.Fatalf("release %s: %v", session, err)
				}
			}
			at := c.start
			for recovery := 1; recovery <= policy.AutomaticRecoveries; recovery++ {
				releaseOnce(fmt.Sprintf("session-%d", recovery))
				tick(at)
				due := stored().NextAutomaticRecoveryAt
				if due.IsZero() {
					t.Fatalf("recovery %d was not scheduled", recovery)
				}
				if acted := tick(due); acted != 1 {
					t.Fatalf("recovery %d acted %d times", recovery, acted)
				}
				at = due.Add(time.Minute)
			}
			if got := stored(); got.AutomaticRecoveryCount != policy.AutomaticRecoveries {
				t.Fatalf("recovery count = %d, want %d", got.AutomaticRecoveryCount, policy.AutomaticRecoveries)
			}
			releaseOnce("last")
			before := stored()
			events, err := st.ListEvents(ctx, order.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Claim(ctx, order.ID, core.WorkOrderClaim{SessionID: "next", ClientToken: "next-token", ClaimantID: "run:usr_a", Agent: "codex", Model: "gpt"})
			var refusal *core.Refusal
			if !errors.As(err, &refusal) || refusal.Code != c.code || refusal.NextStep == nil || refusal.NextStep.Actor != c.actor {
				t.Fatalf("claim before the next check = %v, want code %s for %s", err, c.code, c.actor)
			}
			if !strings.Contains(store.RefusalCauseText(err), "automatic retry is suppressed") {
				t.Fatalf("the refusal lost the store's original error: %q", store.RefusalCauseText(err))
			}
			if c.code == store.RefusalAutomaticRecoveryExhausted && (refusal.Message != "Work order "+order.ID+" has used all of its automatic recoveries." ||
				refusal.NextStep.Command != "conveyor task status "+order.TaskID) {
				t.Fatalf("exhausted refusal = %q %+v", refusal.Message, refusal.NextStep)
			}
			if c.code == store.RefusalPlainReleaseWait && (refusal.NextStep.After != nil || !strings.Contains(refusal.NextStep.Text, "next check")) {
				t.Fatalf("rolled-window refusal step = %+v, want the unscheduled factory wait", refusal.NextStep)
			}
			after := stored()
			if after.State != before.State || after.SessionID != before.SessionID || after.RetrySuppressed != before.RetrySuppressed ||
				after.RetrySuppressionReason != before.RetrySuppressionReason || after.AutomaticRecoveryCount != before.AutomaticRecoveryCount ||
				!after.AutomaticRecoveryWindowStartedAt.Equal(before.AutomaticRecoveryWindowStartedAt) || !after.NextAutomaticRecoveryAt.Equal(before.NextAutomaticRecoveryAt) {
				t.Fatalf("the refused claim changed the order: before %+v after %+v", before, after)
			}
			if later, err := st.ListEvents(ctx, order.TaskID); err != nil || len(later) != len(events) {
				t.Fatalf("the refused claim appended events: %d then %d (err %v)", len(events), len(later), err)
			}
		})
	}
}

// renewalReadStore counts the reads and the command of one renewal and can
// fail either read.
type renewalReadStore struct {
	store.Store
	fullReads, targetReads, holderReads, commands int
	targetErr, holderErr                          error
}

func (s *renewalReadStore) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	s.fullReads++
	return s.Store.GetWorkOrder(ctx, id)
}

func (s *renewalReadStore) GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error) {
	s.targetReads++
	if s.targetErr != nil {
		return core.WorkOrder{}, s.targetErr
	}
	return s.Store.GetWorkOrderWithoutSnapshots(ctx, id)
}

func (s *renewalReadStore) OtherWorkOrderHoldsSession(ctx context.Context, id, session string) (bool, error) {
	s.holderReads++
	if s.holderErr != nil {
		return false, s.holderErr
	}
	return s.Store.OtherWorkOrderHoldsSession(ctx, id, session)
}

func (s *renewalReadStore) RenewWorkerClaimCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaimIdentity, duration time.Duration) (core.WorkOrder, error) {
	s.commands++
	return s.Store.RenewWorkerClaimCommand(ctx, lease, id, claim, duration)
}

// TestRenewalRefusalIdentity proves which error a refused renewal wraps, that
// the answers about a session another order holds, another claimant, and a
// missing order carry no refusal, and which reads each refusal makes
// (component-work-orders rule 2; req-refusal-next-step AC-1.6).
func TestRenewalRefusalIdentity(t *testing.T) {
	t.Parallel()
	ctx, st, service, live := newLifecycleService(t, "renewal-identity")
	task := core.Task{ID: "renewal-holder-task", Workspace: "test", State: core.TaskRunning, CreatedAt: time.Now()}
	job := core.Job{ID: "renewal-holder-job", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	owner := func(session string) core.WorkOrderClaimIdentity {
		return core.WorkOrderClaimIdentity{ClaimantID: "run:owner", SessionID: session}
	}
	for id, session := range map[string]string{live.ID: "live-session", job.ID: "holder-session"} {
		if _, err := storetest.For(st).ClaimWorkOrder(ctx, id, core.WorkOrderClaim{ClaimantID: "run:owner", SessionID: session, ClientToken: session + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	type record struct {
		Order  core.WorkOrder
		Events []core.Event
	}
	records := func() [2]record {
		t.Helper()
		var out [2]record
		for i, id := range []string{live.ID, job.ID} {
			order, err := st.GetWorkOrder(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			events, err := st.ListEvents(ctx, order.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = record{order, events}
		}
		return out
	}
	lost, unauthorized := store.ErrWorkOrderClaimLost, store.ErrWorkOrderClaimUnauthorized
	holderErr, targetErr := errors.New("holder read failed"), errors.New("target read failed")
	for _, test := range []struct {
		name, order          string
		claim                core.WorkOrderClaimIdentity
		targetErr, holderErr error
		want                 error
		code                 string
		reads                [3]int // target reads, holder reads, commands
	}{
		{"foreign", live.ID, owner("holder-session"), nil, nil, unauthorized, "", [3]int{1, 0, 1}},
		{"other-claimant", live.ID, core.WorkOrderClaimIdentity{ClaimantID: "run:other", SessionID: "live-session"}, nil, nil, unauthorized, "", [3]int{1, 0, 1}},
		{"empty", live.ID, owner(""), nil, nil, lost, store.RefusalSessionRequired, [3]int{}},
		{"blank", live.ID, owner(" \t"), nil, nil, lost, store.RefusalSessionRequired, [3]int{}},
		{"missing", "missing-order", owner("holder-session"), nil, nil, unauthorized, "", [3]int{1, 1, 0}},
		{"missing-free", "missing-order", owner("free-session"), nil, nil, lost, "", [3]int{1, 1, 0}},
		{"blank-id", " ", owner("holder-session"), nil, nil, store.ErrNotFound, store.RefusalOrderIDRequired, [3]int{1, 0, 0}},
		{"holder-error", "missing-order", owner("holder-session"), nil, holderErr, holderErr, "", [3]int{1, 1, 0}},
		{"target-error", "missing-order", owner("holder-session"), targetErr, nil, targetErr, "", [3]int{1, 0, 0}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := records()
			reads := &renewalReadStore{Store: st, targetErr: test.targetErr, holderErr: test.holderErr}
			renewing := &Service{Store: reads, ConfigProvider: service.ConfigProvider}
			order, err := renewing.RenewClaimWithLease(ctx, test.claim, test.order, time.Minute)
			if !errors.Is(err, test.want) {
				t.Fatalf("%s renewal = %v, want %v", test.name, err, test.want)
			}
			var refusal *core.Refusal
			if typed := errors.As(err, &refusal); typed != (test.code != "") || (!typed && (err != test.want || err.Error() != test.want.Error())) {
				t.Fatalf("%s renewal = %#v, want code %q or the bare %q", test.name, err, test.code, test.want)
			}
			if test.code != "" && refusal.Code != test.code {
				t.Fatalf("%s renewal code = %q, want %q", test.name, refusal.Code, test.code)
			}
			if test.code == store.RefusalSessionRequired && (refusal.Unchanged != "This call did not extend a lease." || refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalThisAgent ||
				refusal.NextStep.Text != "Send the session_id that claimed work order "+live.ID+"." || refusal.NextStep.Tool != `renew_work_order({"work_order_id":"`+live.ID+`"})`) {
				t.Fatalf("%s renewal refusal = %+v step %+v", test.name, refusal, refusal.NextStep)
			}
			if !reflect.DeepEqual(order, core.WorkOrder{}) {
				t.Fatalf("%s renewal returned %+v with its refusal", test.name, order)
			}
			if got := [3]int{reads.targetReads, reads.holderReads, reads.commands}; got != test.reads || reads.fullReads != 0 {
				t.Fatalf("%s renewal made %v target reads, holder reads, and commands and %d full reads, want %v and 0", test.name, got, reads.fullReads, test.reads)
			}
			if after := records(); !reflect.DeepEqual(after, before) {
				t.Fatalf("%s renewal changed an order or event:\nbefore %+v\nafter  %+v", test.name, before, after)
			}
		})
	}
	// The owner's renewal succeeds and shows in the same records.
	before := records()
	renewed, err := service.RenewClaimWithLease(ctx, owner("live-session"), live.ID, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	after := records()
	if !after[0].Order.LeaseExpiresAt.Equal(renewed.LeaseExpiresAt) || !renewed.LeaseExpiresAt.After(before[0].Order.LeaseExpiresAt) ||
		len(after[0].Events) != len(before[0].Events)+1 || after[0].Events[len(after[0].Events)-1].Kind != "work_order.lease_renewed" || !reflect.DeepEqual(after[1], before[1]) {
		t.Fatalf("the owner's renewal left %+v, want a longer lease and one lease event on the live order alone", after)
	}
}

// A citation of the current version of a converted requirement can use the old
// number. A citation of an earlier version keeps to the text of that version.
func TestCheckpointCitationFollowsAConversion(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	propose := func(version core.RequirementVersion) {
		t.Helper()
		version.RequirementID, version.Content, version.Origin = "req-converted", "# Converted", core.RequirementOriginOperator
		var err error
		if version.Format == "" {
			_, version, err = st.CreateRequirement(ctx, core.Requirement{ID: version.RequirementID, Title: "Converted"}, version)
		} else {
			version, err = st.ProposeRequirementVersion(ctx, version)
		}
		if err == nil {
			_, _, err = st.ConfirmRequirementVersion(ctx, version.RequirementID, version.Version)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	propose(core.RequirementVersion{Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "One."}, {ID: "REQ-2", Statement: "Two."}}})
	propose(core.RequirementVersion{
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Both.", UserStory: &core.RequirementUserStory{AsA: "reader", IWant: "both", SoThat: "it is one"},
			AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Both show."}}}},
		RequirementMetadata: core.RequirementMetadata{Format: core.RequirementFormatStory, LegacyReplacements: []core.RequirementReplacement{
			{SourceID: "REQ-1", TargetRequirementID: "req-converted"}, {SourceID: "REQ-2", TargetRequirementID: "req-converted"}}},
	})
	service := &Service{Store: st}
	for _, c := range []struct {
		version int
		clause  string
		known   bool
	}{{2, "REQ-2", true}, {2, "AC-1.1", true}, {2, "REQ-3", false}, {2, "Overview", false}, {1, "REQ-2", true}, {1, "AC-1.1", false}} {
		exists, known, err := service.checkpointCitation(ctx, core.WorkOrderAuthorityConflictCitation{DocumentID: "req-converted", CitedVersion: c.version, StatementOrSectionID: c.clause})
		if err != nil || !exists || known != c.known {
			t.Fatalf("v%d %s: exists=%t known=%t err=%v, want known=%t", c.version, c.clause, exists, known, err, c.known)
		}
	}
}
