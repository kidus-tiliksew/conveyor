package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// refusalCase is one converted refusal: its code, the actor of its step or
// "" for no step, the step text, and the unchanged text it states.
type refusalCase struct {
	name, code    string
	actor         core.RefusalActor
	step          string
	unchanged     string
	err           error
	is            error
	keepsText     string
	statusCommand string
}

func checkRefusalCase(t *testing.T, tc refusalCase) {
	t.Helper()
	var refusal *core.Refusal
	if !errors.As(tc.err, &refusal) {
		t.Fatalf("%s: %v is not a refusal", tc.name, tc.err)
	}
	if refusal.Code != tc.code || !strings.HasPrefix(refusal.Unchanged, tc.unchanged) || refusal.Unwrap() == nil {
		t.Fatalf("%s: got %+v", tc.name, refusal)
	}
	if tc.actor == "" {
		if refusal.NextStep != nil || !strings.HasSuffix(refusal.Unchanged, tc.statusCommand) {
			t.Fatalf("%s: no-step refusal %+v", tc.name, refusal)
		}
	} else if refusal.NextStep == nil || refusal.NextStep.Actor != tc.actor || refusal.NextStep.Text != tc.step {
		t.Fatalf("%s: step %+v", tc.name, refusal.NextStep)
	}
	if tc.is != nil && !errors.Is(tc.err, tc.is) {
		t.Fatalf("%s: lost errors.Is %v", tc.name, tc.is)
	}
	if tc.keepsText != "" && tc.err.Error() != tc.keepsText {
		t.Fatalf("%s: text %q, want %q", tc.name, tc.err.Error(), tc.keepsText)
	}
}

type noPlanReader struct{}

func (noPlanReader) GetApprovedSpecVersion(context.Context, string) (core.SpecVersion, bool, error) {
	return core.SpecVersion{}, false, nil
}

func (noPlanReader) GetSpecVersion(context.Context, string, int) (core.SpecVersion, bool, error) {
	return core.SpecVersion{}, false, nil
}

// TestRefusalNextStepStoreChecks lists each converted refusal of the store's
// submission, verdict, documentation, and fail-fast checks with its code,
// actor, step or explicit absence, and unchanged text. Every refusal keeps its
// errors.Is chain, and a refusal with no step names the task status read
// with the real task ID (req-refusal-next-step AC-1.1 to AC-1.3, AC-1.5;
// feature-refusal-next-step change 3).
func TestRefusalNextStepStoreChecks(t *testing.T) {
	ctx := context.Background()
	coverage := func(a *core.DoneCriteriaAssessment, verdict string, hasPlan bool) error {
		return ValidateDoneCriteriaCoverage(&a, verdict, hasPlan)
	}
	ledger := map[string]core.FindingLedgerEntry{
		"F-resolved": {FindingID: "F-resolved", Status: core.FindingLedgerResolved},
		"F-decided":  {FindingID: "F-decided", Status: core.FindingLedgerOperatorDecided, OperatorResolution: "overruled"},
		"F-blocking": {FindingID: "F-blocking", Status: core.FindingLedgerOpen, Severity: core.FindingSeverity("p1")},
	}
	dispose := func(id string, status core.FindingDispositionStatus) error {
		return ValidateFindingDispositionsAgainstLedger([]core.FindingDisposition{{FindingID: id, Status: status}}, ledger)
	}
	seats := func(declared, unused *int) error {
		_, err := SubmissionReviewSeats{Declared: declared, Unused: unused}.normalize()
		return err
	}
	one, zero := 1, 0
	order := core.WorkOrder{ID: "task-1-implement-1", TaskID: "task-1", JobID: "job-1"}
	sha := strings.Repeat("a", 40)
	docs := func(e core.DocumentationGateEvidence) error {
		_, err := NormalizeDocumentationGateEvidence(ctx, e)
		return err
	}
	verdictDocs := func(e *core.DocumentationGateEvidence, verdict string, a *core.DocumentationAssessment) error {
		return ValidateDocumentationAssessment(e, verdict, a)
	}
	recorded := &core.DocumentationGateEvidence{TaskID: "task-1", HeadSHA: sha, BaseSHA: sha, MatchedPaths: []string{"docs/a.md"}}
	refused := &core.DocumentationGateEvidence{TaskID: "task-1", Status: "refused", RefusalReason: "policy unreadable"}
	failFast := core.Task{ID: "task-1"}
	failFast.SetupContract.Review.FailFast = true
	verify := core.Task{ID: "task-1"}
	verify.SetupContract.VerifyStage = true
	none := "There is no next step. Read the task status with conveyor task status task-1."
	cases := []refusalCase{
		{name: "coverage required", code: "coverage_required", actor: core.RefusalThisAgent, step: "Assess the done criteria of the plan in done_criteria_coverage.", unchanged: core.RefusalUnchangedVerdict, err: coverage(nil, "approve", true), keepsText: "review done_criteria_coverage assessment is required when an execution plan is present"},
		{name: "coverage applicability", code: "coverage_applicability", actor: core.RefusalThisAgent, step: "Set applicable to true to match whether the task has a plan.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Summary: "s"}, "approve", true)},
		{name: "coverage summary", code: "coverage_summary", actor: core.RefusalThisAgent, step: "Summarize the done criteria coverage.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Applicable: true}, "approve", true)},
		{name: "coverage unexpected", code: "coverage_unexpected", actor: core.RefusalThisAgent, step: "Empty the satisfied list, because the task has no plan.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Summary: "s", Satisfied: []string{"x"}}, "approve", false)},
		{name: "coverage blank", code: "coverage_blank", actor: core.RefusalThisAgent, step: "Fill in or remove the empty finding in the satisfied list.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Applicable: true, Summary: "s", Satisfied: []string{" "}}, "approve", true)},
		{name: "coverage overlap", code: "coverage_overlap", actor: core.RefusalThisAgent, step: "Put each criterion in one list.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Applicable: true, Summary: "s", Satisfied: []string{"x"}, Unverified: []string{"x"}}, "approve", true)},
		{name: "coverage blocks approval", code: "coverage_blocks_approval", actor: core.RefusalThisAgent, step: "Resolve the reported coverage gaps before you approve.", unchanged: core.RefusalUnchangedVerdict, err: coverage(&core.DoneCriteriaAssessment{Applicable: true, Summary: "s", Unsatisfied: []string{"x"}}, "approve", true)},
		{name: "blocking finding required", code: "blocking_finding_required", actor: core.RefusalThisAgent, step: "Cite at least one real p1 or p2 finding with its problem and requested fix.", unchanged: core.RefusalUnchangedVerdict, err: ValidateReviewAcceptance(ctx, noPlanReader{}, core.Task{}, &core.ReviewDecision{Verdict: "changes_requested"}), is: ErrRefusal, keepsText: "changes_requested verdict requires at least one p1 or p2 finding"},
		{name: "approval blocked", code: "approval_blocked", actor: core.RefusalThisAgent, step: "Request changes for the blocking findings.", unchanged: core.RefusalUnchangedVerdict, err: ValidateReviewAcceptance(ctx, noPlanReader{}, core.Task{}, &core.ReviewDecision{Verdict: "approve", Findings: []core.ReviewFinding{{Severity: "p2", Problem: "x", RequestedFix: "y"}}}), is: ErrRefusal},
		{name: "finding severity through acceptance", code: "finding_severity", actor: core.RefusalThisAgent, step: "Set severity to p1, p2, p3, or p4.", unchanged: core.RefusalUnchangedVerdict, err: ValidateReviewAcceptance(ctx, noPlanReader{}, core.Task{}, &core.ReviewDecision{Verdict: "approve", Findings: []core.ReviewFinding{{Severity: "p7", Problem: "x", RequestedFix: "y"}}}), is: ErrRefusal},
		{name: "review verification unavailable", code: "review_verification_unavailable", unchanged: core.RefusalUnchangedVerdict, statusCommand: none, err: ValidateReviewAcceptance(ctx, noPlanReader{}, verify, &core.ReviewDecision{Verdict: "approve", Findings: []core.ReviewFinding{}}), is: ErrVerificationState},
		{name: "seats conflict", code: "seats_conflict", actor: core.RefusalThisAgent, step: "Declare the review seat count only once.", unchanged: core.RefusalUnchangedChange, err: seats(&one, &one)},
		{name: "submission seats", code: "submission_seats", actor: core.RefusalThisAgent, step: "Supply an integer review_seats of 1 or more.", unchanged: core.RefusalUnchangedChange, err: seats(&zero, nil)},
		{name: "submission job missing", code: "submission_job_missing", unchanged: core.RefusalUnchangedChange, statusCommand: none, err: ValidateSubmissionJob(order, core.Job{}, false), is: ErrRefusal, keepsText: "work order task-1-implement-1 job job-1 not found for task task-1"},
		{name: "submission job not running", code: "submission_job_not_running", unchanged: core.RefusalUnchangedChange, statusCommand: none, err: ValidateSubmissionJob(order, core.Job{ID: "job-1", TaskID: "task-1", State: core.JobDone}, true), is: ErrRefusal},
		{name: "finding unknown", code: "finding_unknown", actor: core.RefusalThisAgent, step: "Use a finding ID from this task.", unchanged: core.RefusalUnchangedChange, err: dispose("F-missing", core.FindingDispositionFixed), is: ErrRefusal, keepsText: `finding_id "F-missing" does not exist on this task`},
		{name: "finding resolved", code: "finding_resolved", actor: core.RefusalThisAgent, step: "Omit the resolved finding.", unchanged: core.RefusalUnchangedChange, err: dispose("F-resolved", core.FindingDispositionFixed), is: ErrRefusal},
		{name: "finding decided", code: "finding_decided", actor: core.RefusalThisAgent, step: "Omit the finding that the operator settled.", unchanged: core.RefusalUnchangedChange, err: dispose("F-decided", core.FindingDispositionFixed), is: ErrRefusal},
		{name: "finding blocking", code: "finding_blocking", actor: core.RefusalThisAgent, step: "Address the blocking finding instead of accepting it as advisory.", unchanged: core.RefusalUnchangedChange, err: dispose("F-blocking", core.FindingDispositionAcceptedAdvisory), is: ErrRefusal},
		{name: "docs task missing", code: "docs_task_missing", unchanged: core.RefusalUnchangedChange, statusCommand: "There is no next step. Read the task status.", err: docs(core.DocumentationGateEvidence{})},
		{name: "docs commits", code: "docs_commits", actor: core.RefusalThisAgent, step: "Supply the full commit IDs of the base and head for the comparison.", unchanged: core.RefusalUnchangedChange, err: docs(core.DocumentationGateEvidence{TaskID: "task-1", HeadSHA: "abc"})},
		{name: "docs gate refused", code: "docs_gate_refused", unchanged: core.RefusalUnchangedChange, statusCommand: none, err: docs(core.DocumentationGateEvidence{TaskID: "task-1", HeadSHA: sha, BaseSHA: sha, Status: "refused", RefusalReason: "r"}), is: ErrDocumentationGateUnresolved},
		{name: "docs policy", code: "docs_policy", actor: core.RefusalOperator, step: "Correct the documentation policy at the base commit.", unchanged: core.RefusalUnchangedChange, err: docs(core.DocumentationGateEvidence{TaskID: "task-1", HeadSHA: sha, BaseSHA: sha, PolicyJSON: json.RawMessage(`{"unknown":1}`)})},
		{name: "docs unexpected", code: "docs_unexpected", actor: core.RefusalThisAgent, step: "Omit documentation_assessment, because the task has no documentation evidence.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(nil, "approve", &core.DocumentationAssessment{})},
		{name: "docs unresolved", code: "docs_unresolved", actor: core.RefusalThisAgent, step: "Request changes for the refused documentation check.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(refused, "approve", nil), is: ErrDocumentationUnresolved},
		{name: "docs required", code: "docs_required", actor: core.RefusalThisAgent, step: "Include documentation_assessment in the verdict.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", nil)},
		{name: "docs applicable", code: "docs_applicable", actor: core.RefusalThisAgent, step: "Set documentation_assessment applicable to true.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{})},
		{name: "docs summary", code: "docs_summary", actor: core.RefusalThisAgent, step: "Summarize the documentation assessment.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{Applicable: true})},
		{name: "docs blank", code: "docs_blank", actor: core.RefusalThisAgent, step: "Fill in or remove the empty finding in the unresolved list.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{Applicable: true, Summary: "s", Unresolved: []string{" "}})},
		{name: "docs overlap", code: "docs_overlap", actor: core.RefusalThisAgent, step: "List each documentation finding once.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{Applicable: true, Summary: "s", Unresolved: []string{"x"}, Conflicts: []string{"x"}})},
		{name: "docs paths mismatch", code: "docs_paths_mismatch", actor: core.RefusalThisAgent, step: "Set updated_paths to the paths in the recorded documentation evidence.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{Applicable: true, Summary: "s", UpdatedPaths: []string{"docs/other.md"}})},
		{name: "docs blocks approval", code: "docs_blocks_approval", actor: core.RefusalThisAgent, step: "Request changes for the unresolved documentation findings.", unchanged: core.RefusalUnchangedVerdict, err: verdictDocs(recorded, "approve", &core.DocumentationAssessment{Applicable: true, Summary: "s", UpdatedPaths: []string{"docs/a.md"}, Unresolved: []string{"x"}}), is: ErrDocumentationUnresolved},
		{name: "review round settled", code: "review_round_settled", unchanged: core.RefusalUnchangedVerdict, statusCommand: none, err: ValidateFailFastReviewDecision(failFast, core.ReviewDecision{ReviewRound: 2, Verdict: "approve"}, true), is: ErrReviewRoundSettled},
		{name: "review head stale", code: "review_head_stale", actor: core.RefusalThisAgent, step: "Check the current review head in the task status.", unchanged: core.RefusalUnchangedVerdict, err: ValidateFailFastReviewDecision(failFast, core.ReviewDecision{ReviewRound: 2, Verdict: "changes_requested", HeadSHA: "head-2", ReviewedCommitSHA: "head-1"}, false), is: ErrReviewHeadStale},
	}
	for _, tc := range cases {
		checkRefusalCase(t, tc)
	}
	var stale *core.Refusal
	if errors.As(cases[len(cases)-1].err, &stale); stale.NextStep.Command != "conveyor task status task-1" || stale.NextStep.Tool != `get_task_status({"task_id":"task-1"})` {
		t.Fatalf("stale head step names %+v", stale.NextStep)
	}
}

// TestRefusalNextStepVerificationOperationActors checks the one next step of
// the verification refusals whose remedy names several actors. An unresolved
// earlier outcome gives the operator the investigation. A resolved one keeps
// the calling agent and its remedy. A missing original context is always
// the operator's. An unknown outcome and a foreign holder give the calling
// verifier its own safe act, because the check reads no claim or authorization
// state (req-refusal-next-step AC-1.1; feature-refusal-next-step change 3).
func TestRefusalNextStepVerificationOperationActors(t *testing.T) {
	codes := []string{VerificationCodeOperationInputsChanged, VerificationCodeOperationIdentityMismatch, VerificationCodeOperationPolicyMismatch,
		VerificationCodeOperationAuthorityAndInputsChanged, VerificationCodeOperationAuthorityChanged, VerificationCodeOperationBindingMissing}
	for _, code := range codes {
		for _, state := range []string{"dispatching", "applied"} {
			var refusal *VerificationRefusal
			err := operationConflict(state, code, "key", "Check it.", "Rule.")
			if !errors.As(err, &refusal) || !errors.Is(err, ErrVerificationConflict) || refusal.Code != code {
				t.Fatalf("%s %s: %v", code, state, err)
			}
			unresolved := state == "dispatching"
			switch {
			case unresolved || code == VerificationCodeOperationBindingMissing:
				if refusal.Step == nil || refusal.Step.Actor != core.RefusalOperator || refusal.Step.Text != operationInvestigation[code] || refusal.Step.Text == "" {
					t.Fatalf("%s %s: step %+v", code, state, refusal.Step)
				}
			default:
				if refusal.Step != nil || refusal.Remedy != "Check it." {
					t.Fatalf("%s %s: resolved refusal %+v", code, state, refusal)
				}
			}
		}
	}
	var refusal *VerificationRefusal
	if err := operationOutcomeUnresolved(); !errors.As(err, &refusal) || refusal.Step == nil || refusal.Step.Actor != core.RefusalThisAgent || refusal.Remedy != unresolvedOperationRemedy {
		t.Fatalf("outcome unresolved = %+v", refusal)
	}
	old := VerificationOperation{SubjectKey: "ordinary:fixture", StepID: "step", Target: "api", InputDigest: "digest"}
	row := verificationRow("verification_operations", "held", "owner", "context", "run", "old", "dispatching", old)
	err := verificationForeignOperationConflicts(context.Background(), ownerStateOperationScope{ForeignVerificationOperation{Row: row, OwnerState: core.TaskRunning}}, VerificationCommand{Key: "new", Access: VerificationAccess{TaskID: "other"}}, old, nil)
	if !errors.As(err, &refusal) || refusal.Code != VerificationCodeOperationHeldByAnotherTask || refusal.Step == nil || refusal.Step.Actor != core.RefusalThisAgent ||
		refusal.Step.Text != "Report this attempt blocked and submit operator_action_required." || refusal.Remedy != verificationRemedyForeignOperation {
		t.Fatalf("held by another task = %v %+v", err, refusal)
	}
	f := newRetrySelectionFixture()
	f.attempt("run-latest", 3)
	if _, err = f.start(t); !errors.As(err, &refusal) || refusal.Code != VerificationCodeRetryAuthorizationRequired || refusal.Step == nil ||
		refusal.Step.Actor != core.RefusalThisAgent || refusal.Remedy != verificationRemedyRetry {
		t.Fatalf("retry authorization = %v %+v", err, refusal)
	}
}

// TestSubmissionNotesNormalization checks the one rule that MCP, REST, the
// command line, and every store apply to submission notes: surrounding
// whitespace is trimmed, blank notes are none, the byte limit is inclusive,
// and long, malformed, or control-character notes are typed input refusals
// that leave the change unchanged.
func TestSubmissionNotesNormalization(t *testing.T) {
	accepted := []struct{ in, want string }{
		{"", ""},
		{" \n\t\r ", ""},
		{"  keep\n\tinner\r\nlines  ", "keep\n\tinner\r\nlines"},
		{strings.Repeat("a", MaxSubmissionNotesBytes), strings.Repeat("a", MaxSubmissionNotesBytes)},
		{" " + strings.Repeat("é", MaxSubmissionNotesBytes/2) + "\n", strings.Repeat("é", MaxSubmissionNotesBytes/2)},
	}
	for _, tc := range accepted {
		got, err := NormalizeSubmissionNotes(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeSubmissionNotes(%.20q) = %.20q, %v; want %.20q", tc.in, got, err, tc.want)
		}
	}
	refused := []struct{ name, in, code, step string }{
		{"over limit", strings.Repeat("a", MaxSubmissionNotesBytes+1), "submission_notes_too_long", "Shorten submission_notes to at most 32768 bytes."},
		{"multibyte over limit", strings.Repeat("é", MaxSubmissionNotesBytes/2) + "x", "submission_notes_too_long", "Shorten submission_notes to at most 32768 bytes."},
		{"invalid utf-8", "bad \xff byte", "submission_notes_invalid", "Send submission_notes as plain UTF-8 text."},
		{"nul", "a\x00b", "submission_notes_invalid", "Remove control characters from submission_notes."},
		{"escape", "a\x1bb", "submission_notes_invalid", "Remove control characters from submission_notes."},
		{"c1 control", "a\u0085b", "submission_notes_invalid", "Remove control characters from submission_notes."},
	}
	for _, tc := range refused {
		_, err := NormalizeSubmissionNotes(tc.in)
		checkRefusalCase(t, refusalCase{name: tc.name, code: tc.code, actor: core.RefusalThisAgent, step: tc.step, unchanged: core.RefusalUnchangedChange, err: err})
	}
}

// TestLatestSubmissionNotes checks which recorded submission a reviewer's
// notes come from: the first submitted event of each implement order is its
// submission, the latest submission at the head wins, later events of a
// submitted order never replace its notes, and notes never cross heads.
func TestLatestSubmissionNotes(t *testing.T) {
	event := func(id string, stage core.Stage, state core.WorkOrderState, head, notes string) core.Event {
		payload := map[string]any{"id": id, "stage": stage, "state": state, "head_sha": head}
		if notes != "" {
			payload["submission_notes"] = notes
		}
		raw, _ := json.Marshal(payload)
		return core.Event{Kind: "work_order.updated", Payload: raw}
	}
	events := []core.Event{
		event("impl-1", core.StageImplement, core.WorkOrderClaimed, "", ""),
		event("impl-1", core.StageImplement, core.WorkOrderSubmitted, "head-a", "first notes"),
		// A usage report after submission rewrites the submitted order
		// without notes. It is not a submission.
		event("impl-1", core.StageImplement, core.WorkOrderSubmitted, "head-a", ""),
		{Kind: "job.updated", Payload: json.RawMessage(`{"id":"impl-1","stage":"implement","state":"submitted","head_sha":"head-a","submission_notes":"not a work order event"}`)},
		event("review-1", core.StageReview, core.WorkOrderSubmitted, "head-a", "review order"),
		event("impl-2", core.StageImplement, core.WorkOrderSubmitted, "head-b", "second notes"),
	}
	cases := []struct{ head, want string }{
		{"head-a", "first notes"},
		{"head-b", "second notes"},
		{"", "second notes"},
		{"head-c", ""},
	}
	for _, tc := range cases {
		if got := LatestSubmissionNotes(events, tc.head); got != tc.want {
			t.Fatalf("LatestSubmissionNotes(%q) = %q, want %q", tc.head, got, tc.want)
		}
	}
	// A later submission at the same head without notes delivers none.
	events = append(events, event("impl-3", core.StageImplement, core.WorkOrderSubmitted, "head-a", ""))
	if got := LatestSubmissionNotes(events, "head-a"); got != "" {
		t.Fatalf("resubmitted head without notes delivered %q", got)
	}
	if got := LatestSubmissionNotes(nil, "head-a"); got != "" {
		t.Fatalf("no events delivered %q", got)
	}
}
