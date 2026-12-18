package storetest

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func runFindingLedger(t *testing.T, x Fixture) {
	task, orders := ffRound(t, x, 1, false)
	order := orders[0]
	session := ffClaim(t, x, order)

	// Store boundary enforces verdict/severity compatibility.
	noFindings := ffDecision(order, "changes_requested", session)
	noFindings.Findings = nil
	if err := ffAccept(x, noFindings); err == nil {
		t.Fatal("expected AcceptReviewDecisionCommand with changes_requested and no findings to fail")
	}
	blockingApprove := ffDecision(order, "approve", session)
	blockingApprove.Findings = []core.ReviewFinding{{
		Severity:     core.FindingSeverityP2,
		Problem:      "blocking",
		RequestedFix: "fix",
	}}
	if err := ffAccept(x, blockingApprove); err == nil {
		t.Fatal("expected AcceptReviewDecisionCommand with approve and p2 finding to fail")
	}

	// Refuses unknown reopens_finding_id without side effects.
	badReopen := ffDecision(order, "changes_requested", session)
	badReopen.Findings = []core.ReviewFinding{{
		Severity:         core.FindingSeverityP1,
		Problem:          "bad",
		RequestedFix:     "fix",
		ReopensFindingID: "F-99-1-1",
		ReopenEvidence:   "still failing",
	}}
	if err := ffAccept(x, badReopen); err == nil {
		t.Fatal("expected AcceptReviewDecisionCommand with unknown reopens_finding_id to fail")
	}

	// Accept verdict with P1 + P3 findings -> assigns F-1-1-1 and F-1-1-2.
	decision := ffDecision(order, "changes_requested", session)
	decision.Findings = []core.ReviewFinding{
		{
			Severity:     core.FindingSeverityP1,
			Location:     "internal/core/types.go:10",
			ACRef:        "AC-1.1",
			Problem:      "missing check",
			RequestedFix: "add check",
		},
		{
			Severity:     core.FindingSeverityP3,
			Location:     "internal/core/types.go:20",
			Problem:      "minor naming",
			RequestedFix: "rename helper",
		},
	}
	requireOK(t, ffAccept(x, decision))

	entries, err := x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if len(entries) != 2 {
		t.Fatalf("len(entries)=%d, want 2", len(entries))
	}
	if entries[0].FindingID != "F-1-1-1" || entries[1].FindingID != "F-1-1-2" {
		t.Fatalf("finding IDs = [%s, %s], want [F-1-1-1, F-1-1-2]", entries[0].FindingID, entries[1].FindingID)
	}

	plane := taskops.New(x.Backend)

	// Refuses accepted_advisory on P1 finding.
	if err := plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{{
		FindingID: "F-1-1-1",
		Status:    core.FindingDispositionAcceptedAdvisory,
	}}); err == nil {
		t.Fatal("expected accepted_advisory on p1 finding to be refused")
	}

	// Record valid dispositions: disputed on P1, accepted_advisory on P3.
	requireOK(t, plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{
		{
			FindingID: "F-1-1-1",
			Status:    core.FindingDispositionDisputed,
			Rationale: "check already exists upstream",
		},
		{
			FindingID: "F-1-1-2",
			Status:    core.FindingDispositionAcceptedAdvisory,
		},
	}))

	entries, err = x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if entries[0].Status != core.FindingLedgerDisputed || entries[1].Status != core.FindingLedgerResolved {
		t.Fatalf("statuses = [%s, %s], want [disputed, resolved]", entries[0].Status, entries[1].Status)
	}

	// Park task at GateKindFindingDispute and adjudicate F-1-1-1 as overruled + approve.
	currentTask, err := x.Backend.GetTask(x.Context, task.ID)
	requireOK(t, err)
	_, err = plane.Perform(x.Context, currentTask.ID, taskops.Command{
		Kind:      core.TaskOrderClaim,
		NextStage: core.StageImplement,
	})
	requireOK(t, err)
	_, err = plane.Perform(x.Context, currentTask.ID, taskops.Command{
		Kind:      core.TaskGateFindingDispute,
		NextStage: core.StageImplement,
	})
	requireOK(t, err)

	adjudicatedTask, err := plane.AdjudicateFindings(x.Context, task.ID, []core.FindingAdjudication{{
		FindingID:  "F-1-1-1",
		Resolution: core.AdjudicationOverruled,
		Rationale:  "verified upstream check is sufficient",
	}}, true)
	requireOK(t, err)
	if adjudicatedTask.State != core.TaskAwaiting {
		t.Fatalf("adjudicated task state=%s, want awaiting_human before approve transition", adjudicatedTask.State)
	}
	approvedOutcome, err := plane.Perform(x.Context, task.ID, taskops.Command{Kind: core.TaskInterventionApproveReview})
	requireOK(t, err)
	if approvedOutcome.Task.State != core.TaskApproved {
		t.Fatalf("approved task state=%s, want approved", approvedOutcome.Task.State)
	}
	entries, err = x.Backend.ListTaskFindings(x.Context, task.ID)
	requireOK(t, err)
	if entries[0].Status != core.FindingLedgerOperatorDecided || entries[0].OperatorResolution != string(core.AdjudicationOverruled) {
		t.Fatalf("entry[0] after adjudication = %+v", entries[0])
	}

	// Resolved and overruled findings cannot be overwritten by dispositions.
	if err := plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{{
		FindingID: "F-1-1-2",
		Status:    core.FindingDispositionWontFix,
		Rationale: "cannot overwrite resolved",
	}}); err == nil {
		t.Fatal("expected disposition on resolved finding to be refused")
	}
	if err := plane.RecordFindingDispositions(x.Context, task.ID, []core.FindingDisposition{{
		FindingID: "F-1-1-1",
		Status:    core.FindingDispositionFixed,
		CommitSHA: "abc123",
		Evidence:  "fix verified in tests",
	}}); err == nil || !strings.Contains(err.Error(), "already decided by operator") {
		t.Fatalf("expected operator_decided refusal, got %v", err)
	}

	// Round/seat 0 reviews without a work order do not collide on F-1-1-n.
	tZero := ffTask(t, x, 1, false)
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: tZero.ID + "-rev-a", TaskID: tZero.ID, Stage: core.StageReview, State: core.JobRunning}))
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: tZero.ID + "-rev-b", TaskID: tZero.ID, Stage: core.StageReview, State: core.JobRunning}))
	requireOK(t, ffAccept(x, core.ReviewDecision{
		TaskID: tZero.ID, JobID: tZero.ID + "-rev-a", ReviewWorkOrderID: tZero.ID + "-rev-a",
		ReviewRound: 0, ReviewSeat: 0, Verdict: "changes_requested", ReasonCode: "defect",
		Summary: "first", Feedback: "fix 1", PolicyVersion: 1, MaxBounces: 3,
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "first", RequestedFix: "fix 1"}},
	}))
	if cur, err := x.Backend.GetTask(x.Context, tZero.ID); err != nil {
		t.Fatal(err)
	} else if cur.State == core.TaskQueued {
		_, err = plane.Perform(x.Context, tZero.ID, taskops.Command{Kind: core.TaskOrderClaim, NextStage: core.StageReview})
		requireOK(t, err)
	}
	requireOK(t, ffAccept(x, core.ReviewDecision{
		TaskID: tZero.ID, JobID: tZero.ID + "-rev-b", ReviewWorkOrderID: tZero.ID + "-rev-b",
		ReviewRound: 0, ReviewSeat: 0, Verdict: "changes_requested", ReasonCode: "defect",
		Summary: "second", Feedback: "fix 2", PolicyVersion: 1, MaxBounces: 3,
		Findings: []core.ReviewFinding{{Severity: core.FindingSeverityP1, Problem: "second", RequestedFix: "fix 2"}},
	}))
	zeroEntries, err := x.Backend.ListTaskFindings(x.Context, tZero.ID)
	requireOK(t, err)
	if len(zeroEntries) != 2 || zeroEntries[0].FindingID == zeroEntries[1].FindingID {
		t.Fatalf("expected 2 distinct findings for round/seat 0 reviews, got %+v", zeroEntries)
	}

	// Upheld adjudication requeues to implement with ProjectStages and remains open for disposition.
	if cur, err := x.Backend.GetTask(x.Context, tZero.ID); err != nil {
		t.Fatal(err)
	} else if cur.State == core.TaskQueued {
		_, err = plane.Perform(x.Context, tZero.ID, taskops.Command{Kind: core.TaskOrderClaim, NextStage: core.StageImplement})
		requireOK(t, err)
	}
	_, err = plane.Perform(x.Context, tZero.ID, taskops.Command{Kind: core.TaskGateFindingDispute, NextStage: core.StageImplement})
	requireOK(t, err)
	requeued, err := plane.AdjudicateFindings(x.Context, tZero.ID, []core.FindingAdjudication{{
		FindingID:  zeroEntries[0].FindingID,
		Resolution: core.AdjudicationUpheld,
		Rationale:  "must fix",
	}}, true)
	requireOK(t, err)
	if requeued.State != core.TaskQueued || requeued.NextStage != core.StageImplement || requeued.RecoveryStage != core.StageImplement {
		t.Fatalf("requeued task after upheld adjudication = %+v", requeued)
	}
	requireOK(t, plane.RecordFindingDispositions(x.Context, tZero.ID, []core.FindingDisposition{{
		FindingID: zeroEntries[0].FindingID,
		Status:    core.FindingDispositionFixed,
		CommitSHA: "deadbeef",
		Evidence:  "fixed in commit deadbeef",
	}}))

	// When 2 disputed findings exist, adjudicating only 1 keeps the task in awaiting_human;
	// adjudicating the 2nd moves the task via the normal route.
	tPartial := ffTask(t, x, 1, false)
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: tPartial.ID + "-rev-1", TaskID: tPartial.ID, Stage: core.StageReview, State: core.JobRunning}))
	requireOK(t, ffAccept(x, core.ReviewDecision{
		TaskID: tPartial.ID, JobID: tPartial.ID + "-rev-1", ReviewWorkOrderID: tPartial.ID + "-rev-1",
		ReviewRound: 1, ReviewSeat: 1, Verdict: "changes_requested", ReasonCode: "defect",
		Summary: "two findings", Feedback: "fix both", PolicyVersion: 1, MaxBounces: 3,
		Findings: []core.ReviewFinding{
			{Severity: core.FindingSeverityP1, Problem: "first", RequestedFix: "fix 1"},
			{Severity: core.FindingSeverityP2, Problem: "second", RequestedFix: "fix 2"},
		},
	}))
	if cur, err := x.Backend.GetTask(x.Context, tPartial.ID); err != nil {
		t.Fatal(err)
	} else if cur.State == core.TaskQueued {
		_, err = plane.Perform(x.Context, tPartial.ID, taskops.Command{Kind: core.TaskOrderClaim, NextStage: core.StageImplement})
		requireOK(t, err)
	}
	_, err = plane.Perform(x.Context, tPartial.ID, taskops.Command{Kind: core.TaskGateFindingDispute, NextStage: core.StageImplement})
	requireOK(t, err)
	requireOK(t, plane.RecordFindingDispositions(x.Context, tPartial.ID, []core.FindingDisposition{
		{FindingID: "F-1-1-1", Status: core.FindingDispositionDisputed, Rationale: "disputed 1"},
		{FindingID: "F-1-1-2", Status: core.FindingDispositionDisputed, Rationale: "disputed 2"},
	}))
	partialTask, err := plane.AdjudicateFindings(x.Context, tPartial.ID, []core.FindingAdjudication{{
		FindingID:  "F-1-1-1",
		Resolution: core.AdjudicationOverruled,
		Rationale:  "first overruled",
	}}, false)
	requireOK(t, err)
	if partialTask.State != core.TaskAwaiting || partialTask.GateKind != core.GateKindFindingDispute {
		t.Fatalf("expected task to stay in awaiting_human (finding_dispute) with 1 disputed finding left, got state=%s gate=%s", partialTask.State, partialTask.GateKind)
	}
	finalTask, err := plane.AdjudicateFindings(x.Context, tPartial.ID, []core.FindingAdjudication{{
		FindingID:  "F-1-1-2",
		Resolution: core.AdjudicationUpheld,
		Rationale:  "second upheld",
	}}, true)
	requireOK(t, err)
	if finalTask.State != core.TaskQueued || finalTask.NextStage != core.StageImplement {
		t.Fatalf("expected task to requeue to implement after final disputed finding adjudicated, got state=%s next_stage=%s", finalTask.State, finalTask.NextStage)
	}
}
