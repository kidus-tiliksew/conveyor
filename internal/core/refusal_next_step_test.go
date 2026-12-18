package core

import (
	"errors"
	"strings"
	"testing"
)

// TestRefusalNextStepCoreChecks lists each converted refusal of the core
// checks with its code, actor, step, and unchanged text. Each refusal keeps
// the text the error had before as its message and wraps that error
// (req-refusal-next-step AC-1.1, AC-1.3; feature-refusal-next-step change 3).
func TestRefusalNextStepCoreChecks(t *testing.T) {
	yes, no := true, false
	finding := func(f ReviewFinding) error { _, err := NormalizeReviewFindings([]ReviewFinding{f}); return err }
	disposition := func(d FindingDisposition) error {
		_, err := NormalizeFindingDispositions([]FindingDisposition{d})
		return err
	}
	governance := func(items ...SubmissionGovernanceDisposition) error {
		return ValidateSubmissionGovernanceDispositions(items)
	}
	cases := []struct {
		name, code, step, unchanged, message string
		err                                  error
	}{
		{"finding severity", "finding_severity", "Set severity to p1, p2, p3, or p4.", RefusalUnchangedVerdict, `finding[0]: severity "p9" must be p1, p2, p3, or p4`, finding(ReviewFinding{Severity: "p9", Problem: "x", RequestedFix: "y"})},
		{"finding problem", "finding_problem", "Describe the problem in the finding.", RefusalUnchangedVerdict, "finding[0]: problem is required", finding(ReviewFinding{Severity: "p2", RequestedFix: "y"})},
		{"finding fix", "finding_fix", "Describe the requested fix in the finding.", RefusalUnchangedVerdict, "finding[0]: requested_fix is required", finding(ReviewFinding{Severity: "p2", Problem: "x"})},
		{"reopen evidence", "reopen_evidence", "Supply the evidence for reopening the finding.", RefusalUnchangedVerdict, "finding[0]: reopen_evidence is required when reopens_finding_id is set", finding(ReviewFinding{Severity: "p2", Problem: "x", RequestedFix: "y", ReopensFindingID: "F-1"})},
		{"reopen id", "reopen_id", "Name the finding to reopen.", RefusalUnchangedVerdict, "finding[0]: reopens_finding_id is required when reopen_evidence is set", finding(ReviewFinding{Severity: "p2", Problem: "x", RequestedFix: "y", ReopenEvidence: "e"})},
		{"disposition id", "disposition_id", "Supply the finding ID.", RefusalUnchangedChange, "finding_dispositions[0]: finding_id is required", disposition(FindingDisposition{Status: "fixed"})},
		{"disposition duplicate", "disposition_duplicate", "List each finding once.", RefusalUnchangedChange, `finding_dispositions[1]: duplicate finding_id "F-1"`, func() error {
			_, err := NormalizeFindingDispositions([]FindingDisposition{{FindingID: "F-1", Status: "wont_fix", Rationale: "r"}, {FindingID: "F-1", Status: "wont_fix", Rationale: "r"}})
			return err
		}()},
		{"disposition status", "disposition_status", "Choose fixed, wont_fix, disputed, or accepted_advisory.", RefusalUnchangedChange, `finding_dispositions[0]: invalid status "maybe" (must be fixed, wont_fix, disputed, or accepted_advisory)`, disposition(FindingDisposition{FindingID: "F-1", Status: "maybe"})},
		{"fixed commit", "fixed_commit", "Cite the commit that fixes the finding.", RefusalUnchangedChange, "finding_dispositions[0] (F-1): commit_sha is required when status is fixed", disposition(FindingDisposition{FindingID: "F-1", Status: "fixed", Evidence: "e"})},
		{"fixed evidence", "fixed_evidence", "Include evidence for the fix.", RefusalUnchangedChange, "finding_dispositions[0] (F-1): evidence is required when status is fixed", disposition(FindingDisposition{FindingID: "F-1", Status: "fixed", CommitSHA: "abc"})},
		{"disposition rationale", "disposition_rationale", "Explain this disposition in the rationale.", RefusalUnchangedChange, "finding_dispositions[0] (F-1): rationale is required when status is disputed", disposition(FindingDisposition{FindingID: "F-1", Status: "disputed"})},
		{"design required", "design_required", "Supply a design ID for each governance disposition.", RefusalUnchangedChange, "design_id is required", governance(SubmissionGovernanceDisposition{Disposition: "attach"})},
		{"design action", "design_action", "Choose attach or skip for the design.", RefusalUnchangedChange, `unknown governance disposition "drop"`, governance(SubmissionGovernanceDisposition{DesignID: "d", Disposition: "drop"})},
		{"design repeat", "design_repeat", "List the design once.", RefusalUnchangedChange, `repeated design_id "d"`, governance(SubmissionGovernanceDisposition{DesignID: "d", Disposition: "attach"}, SubmissionGovernanceDisposition{DesignID: "d", Disposition: "attach"})},
		{"skip reason", "skip_reason", "Explain why you skipped the design.", RefusalUnchangedChange, "skip reason is required", governance(SubmissionGovernanceDisposition{DesignID: "d", Disposition: "skip"})},
		{"reason size", "reason_size", "Shorten the reason to at most 1000 bytes.", RefusalUnchangedChange, "reason exceeds 1000 bytes", governance(SubmissionGovernanceDisposition{DesignID: "d", Disposition: "skip", Reason: strings.Repeat("r", SubmissionGovernanceReasonMaxBytes+1)})},
		{"design not candidate", "design_not_candidate", "Use only the current preview candidates.", RefusalUnchangedChange, `governance disposition design_id "d" is not a current candidate (candidates: )`, ValidateSubmissionGovernanceCandidateMembership([]SubmissionGovernanceDisposition{{DesignID: "d", Disposition: "attach"}}, nil)},
		{"documentation duplicate", "documentation_duplicate", "Put each finding in one documentation category.", RefusalUnchangedVerdict, `documentation assessment finding "x" appears in more than one category`, NormalizeDocumentationAssessment(&DocumentationAssessment{Unresolved: []string{"x"}, Conflicts: []string{"x"}})},
		{"governance flags", "governance_flags", "Supply design_applicable and decision_citable.", RefusalUnchangedVerdict, "governance assessment requires design_applicable and decision_citable (or legacy applicable)", NormalizeGovernanceAssessment(&GovernanceAssessment{})},
		{"governance pair", "governance_pair", "Supply design_applicable and decision_citable together.", RefusalUnchangedVerdict, "governance assessment requires both design_applicable and decision_citable", NormalizeGovernanceAssessment(&GovernanceAssessment{DesignApplicable: &yes})},
		{"governance legacy", "governance_legacy", "Set applicable to the same value as design_applicable.", RefusalUnchangedVerdict, "governance assessment legacy applicable must match design_applicable", NormalizeGovernanceAssessment(&GovernanceAssessment{Applicable: &yes, DesignApplicable: &no, DecisionCitable: &no})},
		{"governance duplicate", "governance_duplicate", "Put each finding in one governance category.", RefusalUnchangedVerdict, `governance assessment finding "x" appears in more than one category`, NormalizeGovernanceAssessment(&GovernanceAssessment{DesignApplicable: &yes, DecisionCitable: &yes, CitedIDs: []string{"x"}, UnknownIDs: []string{"x"}})},
		{"blocking finding required", "blocking_finding_required", "Cite at least one real p1 or p2 finding with its problem and requested fix.", RefusalUnchangedVerdict, "changes_requested verdict requires at least one p1 or p2 finding", BlockingFindingRequired()},
		{"approval blocked", "approval_blocked", "Request changes for the blocking findings.", RefusalUnchangedVerdict, "approve verdict cannot include p1 or p2 findings", ApprovalBlocked()},
	}
	if len(cases) != 24 {
		t.Fatalf("table lists %d cases", len(cases))
	}
	for _, tc := range cases {
		var refusal *Refusal
		if !errors.As(tc.err, &refusal) {
			t.Fatalf("%s: %v is not a refusal", tc.name, tc.err)
		}
		step := refusal.NextStep
		if refusal.Code != tc.code || refusal.Message != tc.message || refusal.Unchanged != tc.unchanged || step == nil || step.Actor != RefusalThisAgent || step.Text != tc.step {
			t.Fatalf("%s: got %+v step %+v", tc.name, refusal, step)
		}
		// The message is the text the error had before, and the refusal
		// wraps that error (AC-1.3).
		if tc.err.Error() != tc.message || refusal.Unwrap() == nil || refusal.Unwrap().Error() != tc.message {
			t.Fatalf("%s: text %q cause %v", tc.name, tc.err.Error(), refusal.Unwrap())
		}
	}
}

// TestRefusalNextStepCoreHelpers checks the shared constructors: the status
// step names the real task ID, and a refusal without a step names the task
// status read (req-refusal-next-step AC-1.2, AC-1.5).
func TestRefusalNextStepCoreHelpers(t *testing.T) {
	cause := errors.New("cause")
	none := RefuseWithoutStep(cause, "x_missing", "Something is missing.", RefusalUnchangedChange, "task-1")
	var refusal *Refusal
	if !errors.As(none, &refusal) || refusal.NextStep != nil || !errors.Is(none, cause) ||
		refusal.Unchanged != RefusalUnchangedChange+" There is no next step. Read the task status with conveyor task status task-1." {
		t.Fatalf("no-step refusal = %+v", refusal)
	}
	step := RefusalStatusStep(RefusalOperator, "Read the task status.", "task-1")
	if step.Actor != RefusalOperator || step.Tool != `get_task_status({"task_id":"task-1"})` || step.Command != "conveyor task status task-1" {
		t.Fatalf("status step = %+v", step)
	}
	actor := RefuseActor(cause, "x_actor", "Message.", RefusalUnchangedPlan, RefusalFactory, "Wait.")
	if !errors.As(actor, &refusal) || refusal.NextStep.Actor != RefusalFactory || refusal.Body().ToolText("") != "x_actor: Message. "+RefusalUnchangedPlan+" Next: Conveyor: Wait." {
		t.Fatalf("actor refusal = %+v", refusal)
	}
}
