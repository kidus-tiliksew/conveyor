package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const statedDecisionEffects = "One reader is enough.\n\n## Effects\n\n- Requirements: None. No confirmed requirement changes for req-choice.\n- Cost: None. No money is spent for req-choice.\n- Data access: None. Nobody gains or loses access to data for req-choice.\n- Irreversible acts: None. A later commit restores the present state without loss for req-choice."

func taskChoice(statement string) core.Decision {
	return core.Decision{Kind: core.DecisionStandard, Summary: "One reader parses every file.", Statement: statement, Context: statedDecisionEffects,
		AlternativesRejected: "A reader for each format.", RequirementIDs: []string{"req-choice"}}
}

// newDecisionFixture is the two-seat submission fixture on a store that keeps
// decision modes, with one confirmed requirement and the task in mode.
func newDecisionFixture(t *testing.T, mode core.DecisionMode) (*deltaFixture, store.Backend) {
	t.Helper()
	f := newCarryForwardFixture(t, false, false)
	backend := f.st.(failingSubmissionStore).Store.(store.Backend)
	f.service.Store = backend
	document, version, err := backend.CreateRequirement(f.ctx, core.Requirement{ID: "req-choice", Title: "Choice"}, core.RequirementVersion{
		Content: "# Choice", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep choices."}}, Origin: core.RequirementOriginOperator})
	if err == nil {
		_, _, err = backend.ConfirmRequirementVersion(f.ctx, document.ID, version.Version)
	}
	if err != nil {
		t.Fatal(err)
	}
	setTaskMode(t, f, backend, mode)
	return f, backend
}

func setTaskMode(t *testing.T, f *deltaFixture, backend store.Backend, mode core.DecisionMode) {
	t.Helper()
	person := store.WithActor(f.ctx, store.Actor{ID: "user:mode", Role: core.ActorHuman})
	if _, err := backend.SetDecisionMode(person, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: f.task.ID}, mode); err != nil {
		t.Fatal(err)
	}
}

func (f *deltaFixture) submitDecisions(decisions ...core.Decision) (map[string]any, error) {
	return f.service.SubmitForReviewWithOptions(f.ctx, f.implement, f.sessionID(), f.head, SubmissionOptions{Decisions: decisions})
}

func decisionVerdict(verdict string, coverage ...core.DecisionCoverage) pipeline.Review {
	no := false
	review := pipeline.Review{Verdict: verdict, ReasonCode: "checked", Summary: "The change was checked.", DecisionCoverage: coverage,
		GovernanceAssessment: &core.GovernanceAssessment{DesignApplicable: &no, DecisionCitable: &no, CitedIDs: []string{}, UnknownIDs: []string{}, UngovernedIDs: []string{}, SupersededIDs: []string{}, Conflicts: []string{}}}
	if verdict == "changes_requested" {
		review.Feedback = "Fix it."
		review.Findings = []core.ReviewFinding{{Severity: core.FindingSeverityP2, Location: "internal/a.go", Problem: "wrong", RequestedFix: "right"}}
	}
	return review
}

func (f *deltaFixture) claimSeat(t *testing.T, seat core.WorkOrder) string {
	t.Helper()
	session := "decision-review-" + seat.ID
	if _, err := f.service.Claim(f.ctx, seat.ID, core.WorkOrderClaim{SessionID: session, ClientToken: "token-" + seat.ID, ClaimantID: "reviewer-" + seat.ID, OwnerUserID: "usr-reviewer", Agent: "codex", Model: "reviewer", Lease: time.Hour}); err != nil {
		t.Fatal(err)
	}
	return session
}

func TestSubmissionRecordsDecisionsForReview(t *testing.T) {
	f, backend := newDecisionFixture(t, core.DecisionModeAuto)
	contract, err := f.service.Get(f.ctx, f.implement, f.sessionID())
	if err != nil {
		t.Fatal(err)
	}
	if contract.DecisionMode != core.DecisionModeAuto || len(contract.PendingDecisions) != 0 || !strings.Contains(contract.RolePrompt, "decision mode of this task is Auto") || !strings.Contains(contract.RolePrompt, "submit_for_review") {
		t.Fatalf("implementation contract mode=%q pending=%v", contract.DecisionMode, contract.PendingDecisions)
	}
	first, second := taskChoice("Use one reader."), taskChoice("Use one writer.")
	result, err := f.submitDecisions(first, second)
	if err != nil {
		t.Fatal(err)
	}
	recorded := result["factory_decisions"].([]recordedDecision)
	if len(recorded) != 2 || recorded[0].Lifecycle != core.DecisionPending {
		t.Fatalf("receipt=%+v", recorded)
	}

	// A replay answers the same receipt and records nothing else.
	for name, supplied := range map[string][]core.Decision{"same": {first, second}, "omitted": nil} {
		replay, err := f.submitDecisions(supplied...)
		if err != nil || replay["replayed"] != true || !slices.Equal(replay["factory_decisions"].([]recordedDecision), recorded) {
			t.Fatalf("%s replay=%v err=%v", name, replay, err)
		}
	}
	var refusal *core.Refusal
	if _, err = f.submitDecisions(first, taskChoice("Added by a replay.")); !errors.As(err, &refusal) || refusal.Code != "submission_replay_decisions" {
		t.Fatalf("a replay with another decision: %v", err)
	}
	if pending, err := backend.ListTaskPendingDecisions(f.ctx, f.task.ID); err != nil || len(pending) != 2 {
		t.Fatalf("pending=%d err=%v", len(pending), err)
	}

	if err = f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	seats := f.round(t, 1)
	coverage := []core.DecisionCoverage{{DecisionID: recorded[0].ID, Judgment: core.DecisionAccepted, Summary: "Fits."}, {DecisionID: recorded[1].ID, Judgment: core.DecisionAccepted, Summary: "Fits."}}
	for _, seat := range seats {
		session := f.claimSeat(t, seat)
		contract, err := f.service.Get(f.ctx, seat.ID, session)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(contract.Outbound())
		if err != nil {
			t.Fatal(err)
		}
		var delivered struct {
			Pending []core.Decision `json:"pending_decisions"`
		}
		if err = json.Unmarshal(wire, &delivered); err != nil || len(delivered.Pending) != 2 || delivered.Pending[0].ID != recorded[0].ID || delivered.Pending[0].Statement != first.Statement {
			t.Fatalf("seat %d received %+v err=%v", seat.ReviewSeat, delivered.Pending, err)
		}
		if !strings.Contains(contract.RolePrompt, recorded[0].ID+", "+recorded[1].ID) || contract.DecisionMode != "" {
			t.Fatal("the review contract does not name the pending decisions")
		}
		// A pending choice is no authority of the review.
		if contract.GovernanceSnapshot != nil {
			for _, decision := range contract.GovernanceSnapshot.Decisions {
				if decision.ID == recorded[0].ID {
					t.Fatal("a pending decision is pinned as authority")
				}
			}
		}
		if _, err = f.service.SubmitVerdict(f.ctx, seat.ID, session, decisionVerdict("approve", coverage[0])); !errors.As(err, &refusal) || refusal.Code != "decision_coverage_missing" {
			t.Fatalf("a verdict with one judgment missing: %v", err)
		}
		if _, err = f.service.SubmitVerdict(f.ctx, seat.ID, session, decisionVerdict("approve", coverage...)); err != nil {
			t.Fatal(err)
		}
	}
	state, err := backend.GetTaskDecisionState(f.ctx, f.task.ID)
	if err != nil || !slices.Contains(state.Reviewed, recorded[0].ID) || !slices.Contains(state.Reviewed, recorded[1].ID) {
		t.Fatalf("reviewed=%v err=%v", state.Reviewed, err)
	}
}

// A refused decision stops the submission before the pull request changes.
func TestSubmissionRefusesDecisionBeforeSideEffects(t *testing.T) {
	architecture := taskChoice("Split the store.")
	architecture.Kind, architecture.TargetState, architecture.TransitionRules, architecture.RollbackPlan = core.DecisionArchitecture, "Two stores.", "Move readers first.", "Join them."
	unstated := taskChoice("No effects.")
	unstated.Context = "It is safe."
	paid := taskChoice("Use the paid plan of the parser.")
	for name, test := range map[string]struct {
		mode     core.DecisionMode
		decision core.Decision
		code     string
		want     []string
		absent   string
	}{
		"ask":                {core.DecisionModeAsk, taskChoice("Asked."), "factory_decision_person", []string{"One reader parses every file.", "Technical choice: Asked.", "Alternatives rejected"}, ""},
		"auto architecture":  {core.DecisionModeAuto, architecture, "factory_decision_person", []string{"architecture", "Technical choice"}, ""},
		"effects not stated": {core.DecisionModeAuto, unstated, "factory_decision_effects", []string{"Requirements"}, ""},
		"product-only cost":  {core.DecisionModeProductOnly, paid, "factory_decision_person", []string{"it can spend money", "One reader parses every file."}, "Technical choice"},
	} {
		t.Run(name, func(t *testing.T) {
			f, backend := newDecisionFixture(t, test.mode)
			touched := false
			f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { touched = true; return "", nil }
			_, err := f.submitDecisions(test.decision)
			var refusal *core.Refusal
			if !errors.As(err, &refusal) || refusal.Code != test.code || refusal.NextStep == nil {
				t.Fatalf("error=%v", err)
			}
			for _, want := range test.want {
				if !strings.Contains(refusal.Message, want) {
					t.Errorf("message %q lacks %q", refusal.Message, want)
				}
			}
			if test.absent != "" && strings.Contains(refusal.Message, test.absent) {
				t.Errorf("message %q holds %q", refusal.Message, test.absent)
			}
			order, readErr := backend.GetWorkOrder(f.ctx, f.implement)
			pending, listErr := backend.ListTaskPendingDecisions(f.ctx, f.task.ID)
			if readErr != nil || listErr != nil || order.State != core.WorkOrderClaimed || len(pending) != 0 || touched {
				t.Fatalf("order=%s pending=%d touched=%t", order.State, len(pending), touched)
			}
		})
	}
	f, _ := newDecisionFixture(t, core.DecisionModeAuto)
	leaked := taskChoice("Written by " + f.sessionID() + ".")
	var refusal *core.Refusal
	if _, err := f.submitDecisions(leaked); !errors.As(err, &refusal) || refusal.Code != "factory_decision_secret" || strings.Contains(refusal.Error(), f.sessionID()) {
		t.Fatalf("a decision with the session ID: %v", err)
	}
}

// A new choice ends the approval of a seat that did not judge it. Without one,
// the same fix keeps that approval.
func TestNewDecisionReopensApprovedSeat(t *testing.T) {
	for name, test := range map[string]struct {
		decisions []core.Decision
		seats     int
	}{"no decision": {nil, 1}, "new decision": {[]core.Decision{taskChoice("Decided in the fix.")}, 2}} {
		t.Run(name, func(t *testing.T) {
			f, _ := newDecisionFixture(t, core.DecisionModeAuto)
			f.service.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
				return "diff --git a/internal/a.go b/internal/a.go\n--- a/internal/a.go\n+++ b/internal/a.go\n@@ -1 +1 @@\n-a\n+b\n", nil
			}
			f.mustSubmit(t)
			for i, seat := range f.round(t, 1) {
				verdict := []string{"approve", "changes_requested"}[i]
				if _, err := f.service.SubmitVerdict(f.ctx, seat.ID, f.claimSeat(t, seat), decisionVerdict(verdict)); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			f.claim(t, f.task.ID+"-implement-2")
			f.head = "decision-fix-head"
			findings, err := f.st.ListTaskFindings(f.ctx, f.task.ID)
			if err != nil || len(findings) != 1 {
				t.Fatalf("findings=%v err=%v", findings, err)
			}
			if _, err = f.service.SubmitForReviewWithOptions(f.ctx, f.implement, f.sessionID(), f.head, SubmissionOptions{Decisions: test.decisions,
				FindingDispositions: []core.FindingDisposition{{FindingID: findings[0].FindingID, Status: core.FindingDispositionFixed, CommitSHA: f.head, Evidence: "fixed"}}}); err != nil {
				t.Fatal(err)
			}
			if err = f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
				t.Fatal(err)
			}
			if seats := f.round(t, 2); len(seats) != test.seats {
				t.Fatalf("round 2 opened %d seats, want %d", len(seats), test.seats)
			}
		})
	}
}

// A pending choice of the task cannot answer a finding on the task's change.
func TestPendingDecisionCannotAnswerFinding(t *testing.T) {
	f, backend := newDecisionFixture(t, core.DecisionModeAuto)
	result, err := f.submitDecisions(taskChoice("Keep the reader as it is."))
	if err != nil {
		t.Fatal(err)
	}
	id := result["factory_decisions"].([]recordedDecision)[0].ID
	if err = f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	for _, seat := range f.round(t, 1) {
		coverage := core.DecisionCoverage{DecisionID: id, Judgment: core.DecisionRejected, Summary: "The reader is wrong."}
		if _, err = f.service.SubmitVerdict(f.ctx, seat.ID, f.claimSeat(t, seat), decisionVerdict("changes_requested", coverage)); err != nil {
			t.Fatal(err)
		}
	}
	if err = f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	f.claim(t, f.task.ID+"-implement-2")
	f.head = "decision-answer-head"
	findings, err := f.st.ListTaskFindings(f.ctx, f.task.ID)
	if err != nil || len(findings) == 0 {
		t.Fatalf("findings=%v err=%v", findings, err)
	}
	for name, answer := range map[string]core.FindingDisposition{
		"wont_fix rationale": {Status: core.FindingDispositionWontFix, Rationale: "Settled by " + id + "."},
		"fixed evidence":     {Status: core.FindingDispositionFixed, CommitSHA: f.head, Evidence: "Settled by " + id + "."},
		"fixed rationale":    {Status: core.FindingDispositionFixed, CommitSHA: f.head, Evidence: "The commit.", Rationale: "See " + id + "."},
	} {
		var dispositions []core.FindingDisposition
		for _, finding := range findings {
			answer.FindingID = finding.FindingID
			dispositions = append(dispositions, answer)
		}
		var refusal *core.Refusal
		if _, err = f.service.SubmitForReviewWithOptions(f.ctx, f.implement, f.sessionID(), f.head, SubmissionOptions{FindingDispositions: dispositions}); !errors.As(err, &refusal) || refusal.Code != "finding_pending_decision" {
			t.Fatalf("%s: a finding answered by its own pending decision: %v", name, err)
		}
		if order, err := backend.GetWorkOrder(f.ctx, f.implement); err != nil || order.State != core.WorkOrderClaimed {
			t.Fatalf("%s: order=%s err=%v", name, order.State, err)
		}
		after, err := f.st.ListTaskFindings(f.ctx, f.task.ID)
		if err != nil || len(after) != len(findings) {
			t.Fatalf("%s: findings=%d err=%v", name, len(after), err)
		}
		for _, finding := range after {
			if finding.Status != core.FindingLedgerOpen {
				t.Fatalf("%s: finding %s is %s", name, finding.FindingID, finding.Status)
			}
		}
	}
}
